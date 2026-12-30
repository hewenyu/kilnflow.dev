package autoscale

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func seedHistoryForReuseTest(t *testing.T, h *controllerHarness, provID, tplID, repoID int64, now time.Time) (permRunnerID, pendingJobID int64) {
	t.Helper()
	ctx := t.Context()
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'reuse-demo', 'https://example.invalid/acme/reuse-demo.git', 8)`, repoID)

	for i := range 22 {
		bootDur := 40 * time.Second
		if i < 2 {
			bootDur = 300 * time.Second
		}
		createdAt := now.Add(-time.Duration(30-i) * time.Minute)
		bootedAt := createdAt.Add(bootDur)
		h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, zone, state, created_at, booted_at, terminated_at)
			VALUES ($1, $2, $3, 'us-central1-a', 'terminated', $4, $5, $6)`,
			provID, tplID, fmt.Sprintf("hist-inst-%d", i), createdAt, bootedAt, bootedAt.Add(time.Minute))
	}

	capJSON, err := json.Marshal(store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: 8 * testGiB},
		MaxJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ('perm-reuse-1', '\x01', 'active', $1) RETURNING id`, now).Scan(&permRunnerID); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', false, false, ARRAY['linux/amd64'], ARRAY['oci','host'], $2)`,
		permRunnerID, capJSON)

	specJSON := json.RawMessage(`{"cpu":4,"memory_bytes":8589934592}`)
	for i := range 24 {
		dur := 90 * time.Second
		if i < 4 {
			dur = 600 * time.Second
		}
		var histRunID, histJobID int64
		if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
			VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-hist', 'webhook', $2, 'succeeded') RETURNING id`,
			repoID, fmt.Sprintf("hist-run-%d", i)).Scan(&histRunID); err != nil {
			t.Fatal(err)
		}
		if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'succeeded') RETURNING id`,
			histRunID, specJSON).Scan(&histJobID); err != nil {
			t.Fatal(err)
		}
		fin := now.Add(-time.Duration(30-i) * time.Minute)
		h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
			VALUES ($1, 1, $2, $3, 'succeeded', $4, $5)`,
			histJobID, permRunnerID, fmt.Sprintf("hist-req-%d", i), fin.Add(-dur), fin)
	}

	var runRunningID, runningJobID, runningAttemptID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-running', 'webhook', 'run-running', 'active') RETURNING id`,
		repoID).Scan(&runRunningID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, started_at)
		VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'running', $3) RETURNING id`,
		runRunningID, specJSON, now.Add(-30*time.Second)).Scan(&runningJobID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, started_at)
		VALUES ($1, 1, $2, 'req-running', $3) RETURNING id`,
		runningJobID, permRunnerID, now.Add(-30*time.Second)).Scan(&runningAttemptID); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET current_attempt_id=$1 WHERE id=$2`, runningAttemptID, runningJobID)

	var pendingRunID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-pending', 'webhook', 'run-pending', 'active') RETURNING id`,
		repoID).Scan(&pendingRunID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'pending', $3) RETURNING id`,
		pendingRunID, specJSON, now.Add(-2*time.Minute)).Scan(&pendingJobID); err != nil {
		t.Fatal(err)
	}
	return permRunnerID, pendingJobID
}

func TestController_PolicyHistoryP50AndBootMedianReuse(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-reuse", true, 4)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		HourlyCostUSD: 0.24, MaxInstances: 4, QueueGraceSeconds: 60,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	now := h.now
	permRunnerID, pendingJobID := seedHistoryForReuseTest(t, h, prov.ID, tpl.ID, 7001, now)

	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pass := &reconcilePass{c: h.ctrl, conn: conn, store: h.store.WithConn(conn)}
	cfgMaps, err := pass.loadConfigMaps(ctx)
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	pendingDBJobs, err := cistore.QueryJobs(ctx, conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	planIn, err := pass.buildPlanInput(ctx, cfgMaps, pendingDBJobs)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	if planIn.Policy != ScalePolicyBalanced {
		t.Fatalf("默认策略应为 balanced，实际 %q", planIn.Policy)
	}
	if len(planIn.Templates) != 1 || planIn.Templates[0].EstimatedBoot != 40*time.Second {
		t.Fatalf("模板 EstimatedBoot 应为 40s，实际 %+v", planIn.Templates)
	}
	if len(planIn.PendingJobs) != 1 || planIn.PendingJobs[0].EstimatedDuration != 90*time.Second {
		t.Fatalf("PendingJob EstimatedDuration 应为 90s，实际 %+v", planIn.PendingJobs)
	}
	if len(planIn.RunningJobs) != 1 || planIn.RunningJobs[0].RunnerID != permRunnerID ||
		planIn.RunningJobs[0].EstimatedTotal != 90*time.Second || planIn.RunningJobs[0].Elapsed != 30*time.Second {
		t.Fatalf("RunningJobs 估算不符：%+v", planIn.RunningJobs)
	}

	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 0 {
		t.Fatalf("balanced 复用抑制期间应不建机，实际建机 %d 台", got)
	}

	if err := h.store.SetScalePolicy(ctx, ScalePolicyFast); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET queued_at=$1 WHERE id=$2`, now, pendingJobID)
	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 1 {
		t.Fatalf("fast 策略应零宽限立即建机 1 台，实际 %d 台", got)
	}
}

// 4C8G 实测 7.8 GiB 全链路验证：非严格 4C/8GiB 任务规划开 4C8G、在途不重扩、上线实测 7.8 GiB 不重扩且不误触发快回；
// 严格 4C/8GiB（strict: true）任务则一致升档 8C16G。
func TestController_NominalTierFullLifecycle(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-tier-flow", true, 6)
	t4c8g := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c8g", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.12, MaxInstances: 4, QueueGraceSeconds: 0, FastIdleTimeoutSeconds: 60,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	t8c16g := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-8c16g", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 8, MemoryBytes: 16 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.24, MaxInstances: 4, QueueGraceSeconds: 0,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	const repoID = int64(7101)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'tier-flow', 'https://example.invalid/acme/tier-flow.git', 8)`, repoID)
	var runID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-tier', 'webhook', 'run-tier-1', 'active') RETURNING id`,
		repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	var tierJobID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build-tier', 'build-tier', 'build-tier', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'pending', $2) RETURNING id`,
		runID, h.now).Scan(&tierJobID); err != nil {
		t.Fatal(err)
	}

	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != t4c8g.ID {
		t.Fatalf("非严格 4C/8GiB 应开启 4C8G 模板 %d，实际 %+v", t4c8g.ID, created)
	}

	// 启动中（booting）再次对账：在途容量应命中 4C8G，不得重复扩容。
	mustReconcile(t, h)
	if len(h.fake.Created()) != 1 {
		t.Fatalf("4C8G 在途启动中不应重复扩容，实际建机 %d 台", len(h.fake.Created()))
	}

	// 模拟 4C8G 上线并上报 7.8 GiB 实测容量 + Server 合并的 Nominal（尚未接单）：再次对账不得重扩，也不应被误判无需求快回。
	insts, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(insts) != 1 {
		t.Fatalf("应存在 1 个活跃实例：%v %+v", err, insts)
	}
	real78 := 78 * testGiB / 10
	capJSON := store.MustJSON(store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: real78},
		Limits:  map[string]store.Resources{"oci": {CPU: 4, Memory: real78}},
		MaxJobs: 1,
		Nominal: &store.Resources{CPU: 4, Memory: 8 * testGiB},
	})
	var runnerID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ($1, '\x01', 'active', $2) RETURNING id`, insts[0].Name, h.now).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, cloud_instance_id, platforms, executors, capacity)
		VALUES ($1, 'default', true, true, $2, ARRAY['linux/amd64'], ARRAY['oci','host'], $3)`,
		runnerID, insts[0].ID, capJSON)
	h.exec(`UPDATE cloud_instances SET runner_id=$1, state='online', booted_at=$2 WHERE id=$3`, runnerID, h.now, insts[0].ID)

	// 推进时钟超过 fast_idle_timeout_seconds(60s)：存在非严格 4C/8GiB 任务时，4C8G 不得重复扩容且保持 online（不误触发快回）。
	h.now = h.now.Add(90 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$1 WHERE id=$2`, h.now, runnerID)
	mustReconcile(t, h)
	if len(h.fake.Created()) != 1 {
		t.Fatalf("上线实测 7.8 GiB 的 4C8G 标称机应覆盖 4C/8GiB 任务，不应重复扩容，实际 %d 台", len(h.fake.Created()))
	}
	var instState, termReason string
	if err := h.db.QueryRow(ctx, `SELECT state, termination_reason FROM cloud_instances WHERE id=$1`, insts[0].ID).Scan(&instState, &termReason); err != nil {
		t.Fatal(err)
	}
	if instState != string(InstanceOnline) || termReason != "" {
		t.Fatalf("存在非严格 4C/8GiB 任务时 4C8G 应保持 online 不被快回，实际 state=%q reason=%q", instState, termReason)
	}

	// 新增严格 4C/8GiB（strict: true）任务：跳过 4C8G，一致升档 8C16G。
	if _, err := h.db.Exec(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build-strict', 'build-strict', 'build-strict', '{"cpu":4,"memory_bytes":8589934592,"resources_strict":true}', 'linux/amd64', 'oci', 'pending', $2)`,
		runID, h.now); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != t8c16g.ID {
		t.Fatalf("严格 4C/8GiB 应升档开启 8C16G 模板 %d，实际 %+v", t8c16g.ID, created)
	}

	// 非严格任务结束后仅剩严格 4C/8GiB 任务：4C8G 无法承接该严格任务且已超快回阈值，应触发 queue_empty_idle 排空。
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, tierJobID)
	h.now = h.now.Add(10 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$1 WHERE id=$2`, h.now, runnerID)
	mustReconcile(t, h)
	if err := h.db.QueryRow(ctx, `SELECT state, termination_reason FROM cloud_instances WHERE id=$1`, insts[0].ID).Scan(&instState, &termReason); err != nil {
		t.Fatal(err)
	}
	if instState != string(InstanceDraining) || termReason != "queue_empty_idle" {
		t.Fatalf("仅剩严格 4C/8GiB 任务时 4C8G 应触发快回排空，实际 state=%q reason=%q", instState, termReason)
	}
}

func TestController_FourLevelDurationSigningExclusiveWarmDiskAndSpotHealth(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-p90", true, 4)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c-spot", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.12, DiskGBMonthlyUSD: 0.10, MaxInstances: 2,
		CacheDiskEnabled: true, CacheDiskSizeGB: 50, FastIdleTimeoutSeconds: 60,
		ProviderConfig: json.RawMessage(`{"machine_type":"e2-standard-4","disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})

	now := h.now
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-40*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZonePreempt(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	const repoID = int64(7201)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'p90', 'https://example.invalid/acme/p90.git', 8)`, repoID)
	h.exec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, last_repo_id, state, last_used_at)
		VALUES ($1, $2, 'kiln-cache-warm-1', 'us-central1-a', 'projects/p/zones/us-central1-a/disks/kiln-cache-warm-1', 50, 'pd-balanced', 'linux/amd64', $3, 'idle', $4)`,
		prov.ID, tpl.ID, repoID, now.Add(-5*time.Minute))

	// 模拟已清理临时 Runner 后残留的 attempts（runner_id=NULL，但保留 machine_type='e2-standard-4'）
	var histRunID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-h', 'webhook', 'p90-hist', 'succeeded') RETURNING id`, repoID).Scan(&histRunID); err != nil {
		t.Fatal(err)
	}
	for i, durSec := range []int{150, 180, 210} {
		var jid int64
		if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, $2, 'build', 'build', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`,
			histRunID, fmt.Sprintf("hist-%d", i)).Scan(&jid); err != nil {
			t.Fatal(err)
		}
		h.exec(`INSERT INTO attempts (job_id, epoch, runner_name, acquire_request_id, outcome, started_at, finished_at, runner_cpu, machine_type)
			VALUES ($1, 1, 'purged-eph', $2, 'succeeded', $3, $4, 4, 'e2-standard-4')`,
			jid, fmt.Sprintf("req-h-%d", i), now.Add(-24*time.Hour), now.Add(-24*time.Hour+time.Duration(durSec)*time.Second))
	}

	// 验证 host + signing 运行中任务被 loadRunnerSnapshots 正确计入 Exclusive（与 scheduler.exclusiveFilter 一致）
	var permRunnerID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ('perm-sign', '\x01', 'active', $1) RETURNING id`, now).Scan(&permRunnerID); err != nil {
		t.Fatal(err)
	}
	capJSON, _ := json.Marshal(store.RunnerCapacity{Machine: store.Resources{CPU: 4, Memory: 8 * testGiB}, MaxJobs: 2})
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', false, false, ARRAY['linux/amd64'], ARRAY['host','oci','signing'], $2)`, permRunnerID, capJSON)

	var activeRunID, signJobID, signAttID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-a', 'webhook', 'p90-act', 'active') RETURNING id`, repoID).Scan(&activeRunID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 'sign', 'sign', 'sign', '{"cpu":2,"memory_bytes":4294967296,"signing":{"key":"k"}}', 'linux/amd64', 'host', 'running') RETURNING id`,
		activeRunID).Scan(&signJobID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, started_at)
		VALUES ($1, 1, $2, 'req-sign', $3) RETURNING id`, signJobID, permRunnerID, now.Add(-20*time.Second)).Scan(&signAttID); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET current_attempt_id=$1 WHERE id=$2`, signAttID, signJobID)

	// 待排任务 1：命中 Level 1 (e2-standard-4 -> 180s)；待排任务 2：新任务名命中 Level 3 (repo, platform -> 180s)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES
			('normal', $1, 'p1', 'build', 'build', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'pending', $2),
			('normal', $1, 'p2', 'brand-new', 'brand-new', '{"cpu":2,"memory_bytes":4294967296}', 'linux/amd64', 'oci', 'pending', $2)`,
		activeRunID, now)

	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	pass := &reconcilePass{c: h.ctrl, conn: conn, store: h.store.WithConn(conn)}
	cfgMaps, err := pass.loadConfigMaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pendingDBJobs, err := cistore.QueryJobs(ctx, conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil {
		t.Fatal(err)
	}
	planIn, err := pass.buildPlanInput(ctx, cfgMaps, pendingDBJobs)
	if err != nil {
		t.Fatal(err)
	}

	if len(planIn.WarmCacheDisks) != 1 || planIn.WarmCacheDisks[0].LastRepoID != repoID {
		t.Fatalf("应加载 1 块可用热盘且带仓库亲和，实际 %+v", planIn.WarmCacheDisks)
	}
	if len(planIn.Templates) != 1 || planIn.Templates[0].SpotPreemptRate != 0.25 || planIn.Templates[0].MachineSpec != "e2-standard-4" {
		t.Fatalf("模板应带 SpotPreemptRate=0.25 与 MachineSpec=e2-standard-4，实际 %+v", planIn.Templates)
	}
	if len(planIn.Runners) != 1 || planIn.Runners[0].Exclusive != 1 {
		t.Fatalf("host+signing 运行中任务应计入 Exclusive=1，实际 %+v", planIn.Runners)
	}
	if len(planIn.RunningJobs) != 1 || planIn.RunningJobs[0].EstimatedTotal != 180*time.Second {
		t.Fatalf("运行中 sign 任务应通过 Level 3 兜底得到 180s，实际 %+v", planIn.RunningJobs)
	}
	if len(planIn.PendingJobs) != 2 {
		t.Fatalf("期望 2 条 pending 任务，实际 %d", len(planIn.PendingJobs))
	}
	if got := planIn.PendingJobs[0].EstimatedDurationBySpec["e2-standard-4"]; got != 180*time.Second {
		t.Fatalf("build 任务 Level 1 (e2-standard-4) 应为 180s，实际 %s", got)
	}
	if got := planIn.PendingJobs[1].RepoPlatformDuration; got != 180*time.Second {
		t.Fatalf("brand-new 任务 Level 3 (repo, platform) 应为 180s，实际 %s", got)
	}
}
