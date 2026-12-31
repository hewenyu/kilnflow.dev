package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func explainPlan(t *testing.T, db *store.DB, tables []string, query string, args ...any) string {
	t.Helper()
	ctx := t.Context()
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, tbl := range tables {
		if _, err := conn.Exec(ctx, `VACUUM ANALYZE `+tbl); err != nil {
			t.Fatalf("VACUUM ANALYZE %s 失败：%v", tbl, err)
		}
	}
	if _, err := conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.Exec(ctx, `RESET enable_seqscan`)
	}()

	rows, err := conn.Query(ctx, `EXPLAIN (ANALYZE, FORMAT TEXT) `+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN 失败：%v\nSQL:\n%s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func assertPlanContains(t *testing.T, label, plan string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(plan, p) {
			t.Fatalf("%s 执行计划缺少 %q：\n%s", label, p, plan)
		}
	}
}

func TestQueryJobDurationProfiles_DeduplicatedBoundedAndExplain(t *testing.T) {
	t.Parallel()
	_, db := newTestStore(t)
	ctx := t.Context()

	const repoID = int64(8101)
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES
			($1, 1, 1, 'acme', 'perf-dur', 'https://example.invalid/acme/perf-dur.git'),
			(8102, 1, 1, 'acme', 'perf-noise', 'https://example.invalid/acme/perf-noise.git')`, repoID); err != nil {
		t.Fatal(err)
	}
	// 写入跨仓库/跨 workflow 背景噪音 runs，使规划器按真实选择度选择复合索引。
	if _, err := db.Exec(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		SELECT CASE WHEN g % 2 = 0 THEN 8102 ELSE $1 END,
			'noise-' || (g % 5) || '.yml', 'push', 'refs/heads/main', 'sha', 'webhook', 'noise-' || g, 'succeeded'
		FROM generate_series(1, 1500) g`, repoID); err != nil {
		t.Fatal(err)
	}
	var runnerID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ('r-dur-prof', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 前 30 轮（超出 historyRunScanLimit=200）写入 999s 异常旧数据，后 205 轮写入 60s/180s 近期样本。
	const totalRuns = historyRunScanLimit + 35
	for i := range totalRuns {
		var runID, buildJobID, lintJobID int64
		if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
			VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha', 'webhook', $2, 'succeeded') RETURNING id`,
			repoID, fmt.Sprintf("dur-run-%d", i)).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		startAt := base.Add(time.Duration(i) * time.Minute)
		if i < 30 {
			if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
				VALUES ('normal', $1, 'old-only', 'old-only', 'old-only', '{}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`, runID).Scan(&buildJobID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, machine_type, started_at, finished_at)
				VALUES ($1, 1, $2, '', 'succeeded', 'e2-standard-4', $3, $4)`,
				buildJobID, runnerID, startAt, startAt.Add(999*time.Second)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if i >= totalRuns-10 {
			if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
				VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`, runID).Scan(&buildJobID); err != nil {
				t.Fatal(err)
			}
			spec := "e2-standard-4"
			dur := 180 * time.Second
			if i >= totalRuns-5 {
				spec = "e2-standard-8"
				dur = 60 * time.Second
			}
			if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, machine_type, started_at, finished_at)
				VALUES ($1, 1, $2, '', 'succeeded', $3, $4, $5)`,
				buildJobID, runnerID, spec, startAt, startAt.Add(dur)); err != nil {
				t.Fatal(err)
			}
		}
		if i >= totalRuns-2 {
			if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
				VALUES ('normal', $1, 'lint', 'lint', 'lint', '{}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`, runID).Scan(&lintJobID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, machine_type, started_at, finished_at)
				VALUES ($1, 1, $2, '', 'succeeded', 'e2-standard-2', $3, $4)`,
				lintJobID, runnerID, startAt, startAt.Add(40*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}

	buildKey := jobDurationKey{repoID: repoID, workflow: "ci.yml", jobName: "build", platform: "linux/amd64"}
	lintKey := jobDurationKey{repoID: repoID, workflow: "ci.yml", jobName: "lint", platform: "linux/amd64"}
	oldOnlyKey := jobDurationKey{repoID: repoID, workflow: "ci.yml", jobName: "old-only", platform: "linux/amd64"}
	newKey := jobDurationKey{repoID: repoID, workflow: "ci.yml", jobName: "brand-new", platform: "linux/amd64"}
	armKey := jobDurationKey{repoID: repoID, workflow: "ci.yml", jobName: "arm-job", platform: "linux/arm64"}

	// 刻意传入重复键，验证去重与同 workflow 多任务零 K× 放大。
	est, err := queryJobDurationProfiles(ctx, db, []jobDurationKey{buildKey, buildKey, lintKey, oldOnlyKey, newKey, armKey})
	if err != nil {
		t.Fatal(err)
	}
	if got := est.forJob(buildKey, "e2-standard-4"); got != 180*time.Second {
		t.Fatalf("Level 1 (e2-standard-4) = %s，期望 180s", got)
	}
	if got := est.forJob(buildKey, "e2-standard-8"); got != 60*time.Second {
		t.Fatalf("Level 1 (e2-standard-8) = %s，期望 60s", got)
	}
	if got := est.byJob[buildKey]; got != 120*time.Second {
		t.Fatalf("Level 2 (build) P50 = %s，期望 120s（5×60s + 5×180s）", got)
	}
	if _, ok := est.bySpec[jobDurationSpecKey{repoID: repoID, workflow: "ci.yml", jobName: "lint", platform: "linux/amd64", machineSpec: "e2-standard-2"}]; ok {
		t.Fatal("lint 仅 2 条样本，不应命中 Level 1（需要 >= 3 条）")
	}
	if got := est.forJob(lintKey, "e2-standard-2"); got != 40*time.Second {
		t.Fatalf("Level 2 (lint) = %s，期望 40s", got)
	}
	if _, ok := est.byJob[oldOnlyKey]; ok {
		t.Fatalf("超出最近 %d 轮扫描窗的旧任务不应被全历史扫描纳入：%v", historyRunScanLimit, est.byJob[oldOnlyKey])
	}
	if got := est.forJob(newKey, ""); got != 60*time.Second {
		t.Fatalf("Level 3 (repo, linux/amd64) P50 = %s，期望 60s（12 条近期样本中位数）", got)
	}
	if got := est.forJob(armKey, ""); got != defaultEstimatedJobDuration {
		t.Fatalf("Level 4 兜底 = %s，期望 %s", got, defaultEstimatedJobDuration)
	}

	planL1L2 := explainPlan(t, db, []string{"runs", "jobs", "attempts"}, queryDurationL1L2SQL,
		[]int64{repoID}, []string{"ci.yml"},
		[]int64{repoID, repoID, repoID}, []string{"ci.yml", "ci.yml", "ci.yml"},
		[]string{"build", "lint", "brand-new"}, []string{"linux/amd64", "linux/amd64", "linux/amd64"},
		historyRunScanLimit, historySampleLimit, machineSpecMinSamples)
	assertPlanContains(t, "DB-01 L1+L2", planL1L2, "runs_repo_workflow_id", "Limit", "loops=1")

	planL3 := explainPlan(t, db, []string{"runs", "jobs", "attempts"}, queryDurationL3SQL,
		[]int64{repoID, repoID}, []string{"linux/amd64", "linux/arm64"},
		[]int64{repoID}, historyRunScanLimit, historySampleLimit)
	assertPlanContains(t, "DB-01 L3", planL3, "runs_repo", "Limit", "loops=1")
}

func TestQueryTemplateBootMedians_LateralIndexAndLatest20(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tplA := mustCreateProviderAndTemplate(t, s)
	tplB, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "tpl-no-boot", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 2, MemoryBytes: 4 * testGiB, MaxInstances: 2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for i := range 45 {
		created := base.Add(time.Duration(i) * time.Minute)
		bootDur := 300 * time.Second
		if i >= 25 {
			bootDur = 45 * time.Second
		}
		booted := created.Add(bootDur)
		if _, err := db.Exec(ctx, `INSERT INTO cloud_instances (
			provider_id, template_id, name, state, created_at, booted_at
		) VALUES ($1, $2, $3, 'terminated', $4, $5)`,
			p.ID, tplA.ID, fmt.Sprintf("boot-inst-%d", i), created, booted); err != nil {
			t.Fatal(err)
		}
	}

	medians, err := queryTemplateBootMedians(ctx, db, []int64{tplA.ID, tplA.ID, tplB.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := medians[tplA.ID]; got != 45*time.Second {
		t.Fatalf("模板近 20 条启动中位数 = %s，期望 45s", got)
	}
	if _, ok := medians[tplB.ID]; ok {
		t.Fatalf("无启动样本模板不应返回中位数：%v", medians[tplB.ID])
	}

	plan := explainPlan(t, db, []string{"cloud_instances"}, queryTemplateBootMediansSQL,
		[]int64{tplA.ID, tplB.ID}, historySampleLimit)
	assertPlanContains(t, "DB-07 queryTemplateBootMedians", plan, "cloud_instances_tpl_booted", "Limit")
}

func TestZoneHealth24hSuccessRolloverAndSpotPreemptRate(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateProviderAndTemplate(t, s)
	t0 := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)

	// 1. 窗口内递增，超 24h 窗口后新成功重置为 1 并刷新 last_success_at。
	for range 5 {
		if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", t0); err != nil {
			t.Fatal(err)
		}
	}
	withinWindow := t0.Add(23 * time.Hour)
	if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", withinWindow); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list) != 1 || list[0].SuccessCount != 6 || list[0].LastSuccessAt == nil || !list[0].LastSuccessAt.Equal(withinWindow) {
		t.Fatalf("24h 内成功累计异常：%+v err=%v", list, err)
	}

	afterRollover := withinWindow.Add(25 * time.Hour)
	if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", afterRollover); err != nil {
		t.Fatal(err)
	}
	list, err = s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list) != 1 || list[0].SuccessCount != 1 || list[0].LastSuccessAt == nil || !list[0].LastSuccessAt.Equal(afterRollover) {
		t.Fatalf("超过 24h 窗口后 RecordZoneSuccess 应重置为 1：%+v err=%v", list, err)
	}

	// 2. 迁移前遗留行（last_success_at IS NULL）不应稀释 24h 抢占率，并在新成功时重置。
	if _, err := db.Exec(ctx, `INSERT INTO cloud_zone_health (provider_id, template_id, zone, success_count, preempt_count, last_preempt_at)
		VALUES ($1, $2, 'us-central1-b', 10000, 20, $3)`, p.ID, tpl.ID, afterRollover.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE cloud_zone_health
		SET success_count=10000, last_success_at=$3, preempt_count=20, last_preempt_at=$4
		WHERE provider_id=$1 AND template_id=$2 AND zone='us-central1-a'`,
		p.ID, tpl.ID, afterRollover.Add(-30*time.Hour), afterRollover.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	allHealth, err := s.ListZoneHealthByTemplates(ctx, []int64{tpl.ID})
	if err != nil {
		t.Fatal(err)
	}
	spotTpls := []TemplateSnapshot{{ID: tpl.ID, Spot: true, Zones: []string{"us-central1-a", "us-central1-b"}}}
	rates := computeTemplateSpotPreemptRates(spotTpls, allHealth, afterRollover)
	if math.Abs(rates[tpl.ID]-maxSpotPreemptRate) > 1e-9 {
		t.Fatalf("超过 24h 的旧成功数与 NULL last_success_at 不得稀释抢占率：got=%f want=%f", rates[tpl.ID], maxSpotPreemptRate)
	}

	// 3. 24h 内新鲜成功计数正常参与分母。
	recent := afterRollover.Add(-30 * time.Minute)
	freshRates := computeTemplateSpotPreemptRates(spotTpls, []ZoneHealth{{
		TemplateID:    tpl.ID,
		Zone:          "us-central1-a",
		PreemptCount:  1,
		LastPreemptAt: &recent,
		SuccessCount:  3,
		LastSuccessAt: &recent,
	}}, afterRollover)
	if math.Abs(freshRates[tpl.ID]-0.25) > 1e-9 {
		t.Fatalf("24h 内有效成功应参与分母：got=%f want=0.25", freshRates[tpl.ID])
	}

	// 4. 遗留行（last_success_at IS NULL）收到新成功后重置为 1。
	if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-b", afterRollover); err != nil {
		t.Fatal(err)
	}
	list, err = s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list) != 2 || list[1].SuccessCount != 1 || list[1].LastSuccessAt == nil || !list[1].LastSuccessAt.Equal(afterRollover) {
		t.Fatalf("遗留 NULL last_success_at 行收到新成功后应重置为 1：%+v err=%v", list, err)
	}
}

type purgeKeepIDs struct {
	instID     int64
	idleDiskID int64
	delDiskID  int64
	runnerID   int64
}

func seedPurgeBatchFixture(t *testing.T, db *store.DB, provID, tplID int64, oldTime, newTime time.Time, nExpired int) purgeKeepIDs {
	t.Helper()
	ctx := t.Context()
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustQueryID := func(sql string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	mustExec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (8201, 1, 1, 'o', 'r', 'x')`)
	runID := mustQueryID(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES (8201, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', 'purge-batch-run', 'succeeded') RETURNING id`)

	for i := range nExpired {
		ts := oldTime.Add(-time.Duration(i) * time.Minute)
		mustExec(`INSERT INTO cloud_instances (provider_id, template_id, name, state, billed_reported, terminated_at)
			VALUES ($1, $2, $3, 'terminated', true, $4)`, provID, tplID, fmt.Sprintf("old-inst-%d", i), ts)
		mustExec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, last_used_at)
			VALUES ($1, $2, $3, 'us-central1-a', $4, 50, 'pd-balanced', 'idle', $5)`,
			provID, tplID, fmt.Sprintf("old-idle-disk-%d", i), fmt.Sprintf("fake://old-idle-%d", i), ts)
		mustExec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, billed_reported, deleted_at)
			VALUES ($1, $2, $3, 'us-central1-a', $4, 50, 'pd-balanced', 'deleted', true, $5)`,
			provID, tplID, fmt.Sprintf("old-del-disk-%d", i), fmt.Sprintf("fake://old-del-%d", i), ts)
		runnerID := mustQueryID(`INSERT INTO runners (name, public_key, state) VALUES ($1, '\x01', $2) RETURNING id`,
			fmt.Sprintf("eph-batch-%d", i), store.RunnerRevoked)
		mustExec(`INSERT INTO ci_runners (runner_id, ephemeral, archived_at) VALUES ($1, true, $2)`, runnerID, oldTime)
		jobID := mustQueryID(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, epoch)
			VALUES ('normal', $1, $2, $2, $2, '{}', 'linux/amd64', 'oci', 'succeeded', 1) RETURNING id`, runID, fmt.Sprintf("j-%d", i))
		mustExec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id) VALUES ($1, 1, $2, '')`, jobID, runnerID)
		mustExec(`INSERT INTO auth_nonces (runner_id, nonce) VALUES ($1, $2)`, runnerID, fmt.Sprintf("n-%d", i))
		mustExec(`INSERT INTO enrollment_tokens (token_hash, expires_at, runner_id) VALUES ($1, now(), $2)`, fmt.Sprintf("tok-%d", i), runnerID)
	}

	keep := purgeKeepIDs{
		instID: mustQueryID(`INSERT INTO cloud_instances (provider_id, template_id, name, state, billed_reported, terminated_at)
			VALUES ($1, $2, 'keep-inst', 'terminated', true, $3) RETURNING id`, provID, tplID, newTime),
		idleDiskID: mustQueryID(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, last_used_at)
			VALUES ($1, $2, 'keep-idle-disk', 'us-central1-a', 'fake://keep-idle', 50, 'pd-balanced', 'idle', $3) RETURNING id`, provID, tplID, newTime),
		delDiskID: mustQueryID(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, billed_reported, deleted_at)
			VALUES ($1, $2, 'keep-del-disk', 'us-central1-a', 'fake://keep-del', 50, 'pd-balanced', 'deleted', true, $3) RETURNING id`, provID, tplID, newTime),
		runnerID: mustQueryID(`INSERT INTO runners (name, public_key, state) VALUES ('keep-eph', '\x01', $1) RETURNING id`, store.RunnerRevoked),
	}
	mustExec(`INSERT INTO ci_runners (runner_id, ephemeral, archived_at) VALUES ($1, true, $2)`, keep.runnerID, newTime)
	return keep
}

func explainPlanNoExec(t *testing.T, db *store.DB, tables []string, query string, args ...any) string {
	t.Helper()
	ctx := t.Context()
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, tbl := range tables {
		if _, err := conn.Exec(ctx, `VACUUM ANALYZE `+tbl); err != nil {
			t.Fatalf("VACUUM ANALYZE %s 失败：%v", tbl, err)
		}
	}
	if _, err := conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.Exec(ctx, `RESET enable_seqscan`)
	}()

	rows, err := conn.Query(ctx, `EXPLAIN (FORMAT TEXT) `+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN 失败：%v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestStorePurgeBatched_MultiBatchAndExplain(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	cutoff := time.Now().UTC().Add(-12 * time.Hour)
	oldTime := cutoff.Add(-time.Hour)
	newTime := cutoff.Add(time.Hour)
	p, tpl := mustCreateProviderAndTemplate(t, s)

	const nExpired = 7
	keep := seedPurgeBatchFixture(t, db, p.ID, tpl.ID, oldTime, newTime, nExpired)

	instPlan := explainPlanNoExec(t, db, []string{"cloud_instances"}, purgeExpiredInstancesSQL, cutoff, 3)
	assertPlanContains(t, "DB-07 purgeExpiredInstances", instPlan, "cloud_instances_purge", "Limit")
	diskPlan := explainPlanNoExec(t, db, []string{"cloud_cache_disks"}, purgeDeletedCacheDisksSQL, cutoff, 3)
	assertPlanContains(t, "DB-07 purgeDeletedCacheDisks", diskPlan, "cloud_cache_disks_purge", "Limit")

	// batchSize=3 强制每类资源跨越 3 批完成清理。
	counts, err := s.purgeBatched(ctx, cutoff, 3)
	if err != nil {
		t.Fatalf("purgeBatched 失败：%v", err)
	}
	for _, key := range []string{"cloud_instances", "cloud_cache_disks_expired", "cloud_cache_disks", "ephemeral_runners"} {
		if counts[key] != nExpired {
			t.Fatalf("分批清理 %s = %d，期望 %d（全量计数=%+v）", key, counts[key], nExpired, counts)
		}
	}
	if _, err := s.GetInstance(ctx, keep.instID); err != nil {
		t.Fatalf("未过期实例应保留：%v", err)
	}
	if d, err := s.GetCacheDisk(ctx, keep.idleDiskID); err != nil || d.State != CacheDiskIdle {
		t.Fatalf("未过期闲置盘应保持 idle：%+v err=%v", d, err)
	}
	if _, err := s.GetCacheDisk(ctx, keep.delDiskID); err != nil {
		t.Fatalf("未过期已删盘记录应保留：%v", err)
	}
	var keepRunnerCount, remainingAttemptsWithNilName int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM runners WHERE id=$1`, keep.runnerID).Scan(&keepRunnerCount); err != nil || keepRunnerCount != 1 {
		t.Fatalf("未过期临时 Runner 应保留：count=%d err=%v", keepRunnerCount, err)
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM attempts WHERE runner_name IS NULL`).Scan(&remainingAttemptsWithNilName); err != nil || remainingAttemptsWithNilName != 0 {
		t.Fatalf("所有被清理 Runner 的 attempts 都应回填 runner_name：nil_count=%d err=%v", remainingAttemptsWithNilName, err)
	}
}

func TestReplayJobsBoundedAndMonthlyUsageLimit(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	// 1. loadReplayJobsLimit：命中 jobs_normal_queued_at，仅截断保留最近 limit 条且返回升序。
	const repoID = int64(8301)
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES ($1, 1, 1, 'acme', 'replay-cap', 'https://example.invalid/acme/replay-cap.git')`, repoID); err != nil {
		t.Fatal(err)
	}
	var runnerID, runID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ('r-replay-cap', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha', 'webhook', 'replay-cap-run', 'succeeded') RETURNING id`, repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	var jobIDs []int64
	for i := range 5 {
		var jid int64
		qAt := base.Add(time.Duration(i+1) * time.Minute)
		if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
			VALUES ('normal', $1, $2, 'build', 'build', '{"cpu":2,"memory_bytes":4294967296}', 'linux/amd64', 'oci', 'succeeded', $3) RETURNING id`,
			runID, fmt.Sprintf("j-%d", i), qAt).Scan(&jid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
			VALUES ($1, 1, $2, '', 'succeeded', $3, $4)`, jid, runnerID, qAt, qAt.Add(30*time.Second)); err != nil {
			t.Fatal(err)
		}
		jobIDs = append(jobIDs, jid)
	}

	gotJobs, repoIDs, err := loadReplayJobsLimit(ctx, db, base, base.Add(10*time.Minute), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotJobs) != 3 || len(repoIDs) != 1 || repoIDs[0] != repoID {
		t.Fatalf("应截断为最近 3 条任务：jobs=%d repos=%v", len(gotJobs), repoIDs)
	}
	if gotJobs[0].ID != jobIDs[2] || gotJobs[1].ID != jobIDs[3] || gotJobs[2].ID != jobIDs[4] {
		t.Fatalf("应保留最近 3 条任务并按 QueuedAt 升序返回：got=[%d,%d,%d] want=[%d,%d,%d]",
			gotJobs[0].ID, gotJobs[1].ID, gotJobs[2].ID, jobIDs[2], jobIDs[3], jobIDs[4])
	}

	replayPlan := explainPlan(t, db, []string{"jobs", "runs", "attempts"}, loadReplayJobsSQL,
		base, base.Add(10*time.Minute), defaultReplayMaxJobs)
	assertPlanContains(t, "DB-11 loadReplayJobs", replayPlan, "jobs_normal_queued_at", "Limit")

	// 2. ListMonthlyUsage(ctx, "") 默认限制最近 24 个有记录月份；指定历史月份仍可直查。
	startMonth := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 26 {
		m := startMonth.AddDate(0, i, 0).Format("2006-01")
		for _, tplName := range []string{"tpl-a", "tpl-b"} {
			if _, err := db.Exec(ctx, `INSERT INTO cloud_usage_monthly (
				month, provider_kind, provider_name, template_name, spot, launches, estimated_cost_usd
			) VALUES ($1, 'gcp', 'gcp-1', $2, true, 1, 0.5)`, m, tplName); err != nil {
				t.Fatal(err)
			}
		}
	}

	recentUsage, err := s.ListMonthlyUsage(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recentUsage) != 24*2 {
		t.Fatalf("默认月度查询应返回最近 24 个月共 48 行，实际 %d", len(recentUsage))
	}
	if recentUsage[0].Month != "2026-02" || recentUsage[len(recentUsage)-1].Month != "2024-03" {
		t.Fatalf("月份边界不符：first=%s last=%s", recentUsage[0].Month, recentUsage[len(recentUsage)-1].Month)
	}
	oldMonthUsage, err := s.ListMonthlyUsage(ctx, "2024-01")
	if err != nil || len(oldMonthUsage) != 2 {
		t.Fatalf("显式指定超 24 个月历史月份仍应可查：len=%d err=%v", len(oldMonthUsage), err)
	}

	usagePlan := explainPlan(t, db, []string{"cloud_usage_monthly"}, listMonthlyUsageRecentSQL, defaultMonthlyUsageMonths)
	assertPlanContains(t, "DB-11 ListMonthlyUsage", usagePlan, "cloud_usage_monthly_pkey", "Limit")
}

type sqlQueryCounter struct {
	mu      sync.Mutex
	queries []string
}

func (c *sqlQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.queries = append(c.queries, data.SQL)
	c.mu.Unlock()
	return ctx
}

func (c *sqlQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *sqlQueryCounter) reset() {
	c.mu.Lock()
	c.queries = nil
	c.mu.Unlock()
}

func (c *sqlQueryCounter) countMatching(substrs ...string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, q := range c.queries {
		matched := true
		for _, sub := range substrs {
			if !strings.Contains(q, sub) {
				matched = false
				break
			}
		}
		if matched {
			n++
		}
	}
	return n
}

func TestController_ReconcilePassDeduplicatesQueries(t *testing.T) {
	t.Parallel()
	dsn := pgtest.URL(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &sqlQueryCounter{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	ctx := t.Context()
	db := store.New(pool)
	s := NewStore(db, testMasterKey(17))
	if err := s.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-dedupe", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 4,
		Config: json.RawMessage(`{"project_id":"p1","cluster_tag":"kiln-test"}`), Credentials: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: prov.ID, Name: "linux-dedupe", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 4,
		QueueGraceSeconds: 300, FastIdleTimeoutSeconds: 0,
		CacheDiskEnabled: true, CacheDiskSizeGB: 50,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"],"disk_type":"pd-balanced"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curNow := now
	drv := fakecloud.NewDriver(cloud.KindGCP)
	ctrl := NewController(ControllerConfig{
		Interval:       time.Hour,
		OrphanInterval: 10 * time.Second,
		BootTimeout:    12 * time.Minute,
		ClusterTag:     "kiln-test",
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curNow
		},
	}, ControllerDeps{
		DB:       db,
		Store:    s,
		Registry: cloud.NewRegistry(drv),
		Hub:      notify.NewHub(),
	})

	// 准备 1 台活跃在线实例（未超时）、1 块兼容闲置缓存盘、1 条宽限期内 pending 任务，使整轮 5 个阶段全部运行但不触发云端写操作。
	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-steady", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "fake://vm-steady"); err != nil {
		t.Fatal(err)
	}
	var runnerID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at) VALUES ('vm-steady', '\x01', 'active', $1) RETURNING id`, now).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, cloud_instance_id)
		VALUES ($1, 'default', true, true, ARRAY['linux/amd64'], ARRAY['oci'], $2)`, runnerID, inst.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE cloud_instances SET state='online', runner_id=$2, created_at=$3, booted_at=$3 WHERE id=$1`, inst.ID, runnerID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state, last_used_at)
		VALUES ($1, $2, 'kiln-cache-steady-1', 'us-central1-a', 'fake://disk-steady', 50, 'pd-balanced', 'linux/amd64', 'idle', $3)`,
		prov.ID, tpl.ID, now); err != nil {
		t.Fatal(err)
	}
	drv.Provider().SeedDisk(cloud.RemoteDisk{
		Name: "kiln-cache-steady-1", Zone: "us-central1-a", ProviderRef: "fake://disk-steady",
		Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln-test", "kiln-disk-role": "cache"},
		CreatedAt: now.Add(-time.Hour),
	})
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (8401, 1, 1, 'o', 'r', 'x')`); err != nil {
		t.Fatal(err)
	}
	var runID int64
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES (8401, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', 'dedupe-run', 'active') RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	specRaw, _ := json.Marshal(workflow.Spec{CPU: 4, MemoryBytes: 8 * testGiB})
	if _, err := db.Exec(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'p1', 'build', 'build', $2, 'linux/amd64', 'oci', 'pending', $3)`, runID, specRaw, now); err != nil {
		t.Fatal(err)
	}

	// 推进 15s（仍在线且在 300s 宽限期内，同时超过 10s OrphanInterval），覆盖 5 个阶段全路径且零云端写操作。
	mu.Lock()
	curNow = now.Add(15 * time.Second)
	mu.Unlock()
	tracer.reset()
	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 失败：%v", err)
	}

	if got := tracer.countMatching("FROM cloud_providers", "ORDER BY id"); got != 1 {
		t.Fatalf("单次 ReconcileOnce 应仅查询 1 次 ListProviders，实际 %d 次", got)
	}
	if got := tracer.countMatching("FROM cloud_templates", "ORDER BY priority, id"); got != 1 {
		t.Fatalf("单次 ReconcileOnce 应仅查询 1 次 ListTemplates，实际 %d 次", got)
	}
	if got := tracer.countMatching("FROM cloud_instances ci", activeInstanceStatesSQL); got != 1 {
		t.Fatalf("单次 ReconcileOnce 应仅查询 1 次 ListActiveInstances，实际 %d 次", got)
	}
	if got := tracer.countMatching("FROM cloud_cache_disks", activeCacheDiskStatesSQL); got != 1 {
		t.Fatalf("单次 ReconcileOnce 应仅查询 1 次 ListNonTerminalCacheDisks，实际 %d 次", got)
	}
	if got := tracer.countMatching("FROM cloud_cache_disks", "WHERE state='deleting'"); got != 0 {
		t.Fatalf("无待删盘时不应额外查询 ListDeletingCacheDisks，实际 %d 次", got)
	}
	if got := tracer.countMatching("FROM cloud_cache_disks", "WHERE state='idle'"); got != 0 {
		t.Fatalf("缓存有效时不应额外查询 ListIdleCacheDisks，实际 %d 次", got)
	}

	// 验证策略淘汰写变更后会失效缓存，同轮 reclaimDisks 立刻删除刚被标记为 deleting 的缓存盘。
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: prov.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors,
		CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		QueueGraceSeconds: tpl.QueueGraceSeconds, CacheDiskEnabled: false,
		ProviderConfig: tpl.ProviderConfig,
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("淘汰盘轮次 ReconcileOnce 失败：%v", err)
	}
	disk, err := s.GetCacheDiskByName(ctx, "kiln-cache-steady-1")
	if err != nil {
		t.Fatal(err)
	}
	if disk.State != CacheDiskDeleted {
		t.Fatalf("策略标记 deleting 后应在同一 pass 内被 reclaimDisks 删除，实际状态 %s last_error=%q", disk.State, disk.LastError)
	}
}

func TestQueryJobsHasDownstream_IndexAndCurrentRerun(t *testing.T) {
	t.Parallel()
	_, db := newTestStore(t)
	ctx := t.Context()

	const repoID = int64(8501)
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES ($1, 1, 1, 'acme', 'downstream-perf', 'https://example.invalid/acme/downstream-perf.git')`, repoID); err != nil {
		t.Fatal(err)
	}
	// 写入噪音 runs 与 jobs，确保规划器命中 jobs_run_id_rerun_job_key_key 索引。
	if _, err := db.Exec(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		SELECT $1, 'noise.yml', 'push', 'refs/heads/main', 'sha', 'webhook', 'ds-noise-' || g, 'succeeded'
		FROM generate_series(1, 300) g`, repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state)
		SELECT 'normal', id, 0, 'n', 'n', 'n', '{}', 'linux/amd64', 'oci', 'succeeded'
		FROM runs WHERE repo_id=$1 AND workflow='noise.yml'`, repoID); err != nil {
		t.Fatal(err)
	}

	// activeRun 当前 rerun=1：
	// - pCurrent 被当前 rerun=1 的 waiting 任务依赖 → true
	// - pOldRerun 仅被旧 rerun=0 的 waiting 任务依赖 → false
	// - pNonWaiting 仅被当前 rerun=1 的 pending/running 任务依赖 → false
	var activeRunID, doneRunID int64
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state, current_rerun)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-a', 'webhook', 'ds-active', 'active', 1) RETURNING id`, repoID).Scan(&activeRunID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state, current_rerun)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-d', 'webhook', 'ds-done', 'succeeded', 0) RETURNING id`, repoID).Scan(&doneRunID); err != nil {
		t.Fatal(err)
	}

	mustInsertJob := func(runID int64, rerun int, key, state string, needs []int64) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, needs)
			VALUES ('normal', $1, $2, $3, $3, $3, '{}', 'linux/amd64', 'oci', $4, $5) RETURNING id`,
			runID, rerun, key, state, needs).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	pCurrent := mustInsertJob(activeRunID, 1, "web", "pending", []int64{})
	pOldRerun := mustInsertJob(activeRunID, 1, "lint", "pending", []int64{})
	pNonWaiting := mustInsertJob(activeRunID, 1, "fmt", "pending", []int64{})
	pDoneRun := mustInsertJob(doneRunID, 0, "done-up", "pending", []int64{})

	_ = mustInsertJob(activeRunID, 1, "build", "waiting", []int64{pCurrent})
	_ = mustInsertJob(activeRunID, 0, "old-downstream", "waiting", []int64{pOldRerun})
	_ = mustInsertJob(activeRunID, 1, "already-ready", "pending", []int64{pNonWaiting})
	_ = mustInsertJob(doneRunID, 0, "done-down", "waiting", []int64{pDoneRun})

	got, err := queryJobsHasDownstream(ctx, db, []int64{activeRunID, doneRunID}, []int64{pCurrent, pOldRerun, pNonWaiting, pDoneRun})
	if err != nil {
		t.Fatal(err)
	}
	if !got[pCurrent] {
		t.Fatalf("当前 rerun 的 waiting 下游依赖应命中 pCurrent=%d：%+v", pCurrent, got)
	}
	if got[pOldRerun] || got[pNonWaiting] || got[pDoneRun] {
		t.Fatalf("旧 rerun / 非 waiting / 非 active run 不应命中：%+v", got)
	}

	// 空切片短路不触发数据库异常。
	emptyGot, err := queryJobsHasDownstream(ctx, db, nil, nil)
	if err != nil || len(emptyGot) != 0 {
		t.Fatalf("空切片应短路返回空集：got=%+v err=%v", emptyGot, err)
	}

	plan := explainPlan(t, db, []string{"runs", "jobs"}, queryJobsHasDownstreamSQL,
		[]int64{activeRunID, doneRunID}, []int64{pCurrent, pOldRerun, pNonWaiting, pDoneRun})
	assertPlanContains(t, "HasDownstream", plan, "jobs_run_id_rerun_job_key_key")
}
