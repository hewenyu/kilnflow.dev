package autoscale

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestSimulateReplay_PolicyComparison(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)

	tpl := linuxTemplate(10, 1, "linux-4c", 4, 8, 1, true, 0.36)
	tpl.QueueGrace = 30 * time.Second
	tpl.EstimatedBoot = 60 * time.Second
	tpl.MinBillingSeconds = 60
	tpl.MaxInstances = 8

	req := testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)
	var jobs []ReplayJob
	nextID := int64(1)
	addJob := func(runID int64, jobName string, offset, dur time.Duration) {
		jobs = append(jobs, ReplayJob{
			ID:       nextID,
			RepoID:   100,
			RunID:    runID,
			Workflow: "ci.yml",
			JobName:  jobName,
			QueuedAt: base.Add(offset),
			Duration: dur,
			Req:      req,
			Priority: 1,
		})
		nextID++
	}

	// 初始任务占满常驻机（120s），t+20s 突发涌入 8 个 120s 任务，t+400s 再涌入 4 个 45s 短任务。
	addJob(1, "build", 0, 120*time.Second)
	for i := range 8 {
		addJob(2+int64(i/2), "build", 20*time.Second+time.Duration(i)*time.Second, 120*time.Second)
	}
	for i := range 4 {
		addJob(10+int64(i), "lint", 400*time.Second+time.Duration(i)*2*time.Second, 45*time.Second)
	}

	in := ReplayInput{
		WindowStart:      base,
		WindowEnd:        base.Add(30 * time.Minute),
		Providers:        []ProviderSnapshot{gcpProvider(1, true, 8)},
		Templates:        []TemplateSnapshot{tpl},
		PermanentRunners: []RunnerSnapshot{linuxPerm(1, 4, 8, 1)},
		Jobs:             jobs,
		Scenarios: []ReplayScenario{
			{Policy: ScalePolicyFrugal, FastIdleSeconds: 60},
			{Policy: ScalePolicyBalanced, FastIdleSeconds: 60},
			{Policy: ScalePolicyFast, FastIdleSeconds: 60},
		},
		GlobalMaxInstances: 8,
	}

	report := SimulateReplay(in)
	report2 := SimulateReplay(in)
	if report.JobsCount != len(jobs) || report.RunsCount != 9 {
		t.Fatalf("报告统计异常：jobs=%d runs=%d", report.JobsCount, report.RunsCount)
	}
	if len(report.Results) != 3 {
		t.Fatalf("期望 3 组场景结果，实际 %d", len(report.Results))
	}
	for i := range report.Results {
		if report.Results[i] != report2.Results[i] {
			t.Fatalf("场景 %d 回放结果不确定：run1=%+v run2=%+v", i, report.Results[i], report2.Results[i])
		}
		if report.Results[i].JobsTotal != len(jobs) {
			t.Fatalf("场景 %d JobsTotal=%d，期望 %d", i, report.Results[i].JobsTotal, len(jobs))
		}
	}

	frugal, balanced, fast := report.Results[0], report.Results[1], report.Results[2]
	if frugal.Launches > balanced.Launches || balanced.Launches > fast.Launches || frugal.Launches >= fast.Launches {
		t.Fatalf("期望 frugal(%d) <= balanced(%d) <= fast(%d) 且 frugal < fast",
			frugal.Launches, balanced.Launches, fast.Launches)
	}
	if frugal.EstimatedCostUSD > fast.EstimatedCostUSD || frugal.EstimatedCostUSD >= fast.EstimatedCostUSD {
		t.Fatalf("期望 frugal 费用(%.6f) < fast 费用(%.6f)", frugal.EstimatedCostUSD, fast.EstimatedCostUSD)
	}
	if fast.QueueWaitP95Sec > frugal.QueueWaitP95Sec || fast.QueueWaitP95Sec >= frugal.QueueWaitP95Sec {
		t.Fatalf("期望 fast P95 排队等待(%.2fs) < frugal P95 排队等待(%.2fs)", fast.QueueWaitP95Sec, frugal.QueueWaitP95Sec)
	}
	if fast.CompletionP95Sec > frugal.CompletionP95Sec {
		t.Fatalf("期望 fast P95 完成耗时(%.2fs) <= frugal P95 完成耗时(%.2fs)", fast.CompletionP95Sec, frugal.CompletionP95Sec)
	}
}

func TestSimulateReplay_FastIdleImpactAndMinBilling(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)

	tpl := linuxTemplate(10, 1, "linux-4c", 4, 8, 1, false, 0.36)
	tpl.EstimatedBoot = 60 * time.Second
	tpl.MinBillingSeconds = 60
	req := testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)

	jobs := []ReplayJob{
		{ID: 1, RepoID: 1, RunID: 1, Workflow: "ci.yml", JobName: "test", QueuedAt: base, Duration: 120 * time.Second, Req: req},
		{ID: 2, RepoID: 1, RunID: 2, Workflow: "ci.yml", JobName: "test", QueuedAt: base.Add(15 * time.Minute), Duration: 120 * time.Second, Req: req},
	}
	report := SimulateReplay(ReplayInput{
		WindowStart: base,
		WindowEnd:   base.Add(time.Hour),
		Providers:   []ProviderSnapshot{gcpProvider(1, true, 4)},
		Templates:   []TemplateSnapshot{tpl},
		Jobs:        jobs,
		Scenarios: []ReplayScenario{
			{Policy: ScalePolicyFast, FastIdleSeconds: 300},
			{Policy: ScalePolicyFast, FastIdleSeconds: 30},
		},
		GlobalMaxInstances: 4,
	})
	slowIdle, quickIdle := report.Results[0], report.Results[1]
	if quickIdle.UtilizationPct <= slowIdle.UtilizationPct+20.0 {
		t.Fatalf("缩短 FastIdleSeconds 应显著提升利用率：300s=%.2f%% 30s=%.2f%%", slowIdle.UtilizationPct, quickIdle.UtilizationPct)
	}
	if quickIdle.TotalVMSeconds >= slowIdle.TotalVMSeconds || quickIdle.EstimatedCostUSD >= slowIdle.EstimatedCostUSD {
		t.Fatalf("缩短 FastIdleSeconds 应降低 VM 总时长与费用：300s=%+v 30s=%+v", slowIdle, quickIdle)
	}

	// 验证不足 1 分钟存活实例严格按 60 秒最低计费（MinBillingSeconds）核算。
	shortTpl := linuxTemplate(11, 1, "linux-fastboot", 4, 8, 1, false, 3.60)
	shortTpl.EstimatedBoot = 10 * time.Second
	shortTpl.MinBillingSeconds = 60
	minBillReport := SimulateReplay(ReplayInput{
		WindowStart: base,
		WindowEnd:   base.Add(10 * time.Minute),
		Providers:   []ProviderSnapshot{gcpProvider(1, true, 2)},
		Templates:   []TemplateSnapshot{shortTpl},
		Jobs: []ReplayJob{
			{ID: 1, RepoID: 1, RunID: 1, QueuedAt: base, Duration: 10 * time.Second, Req: req},
		},
		Scenarios:          []ReplayScenario{{Policy: ScalePolicyFast, FastIdleSeconds: 5}},
		GlobalMaxInstances: 2,
	})
	res := minBillReport.Results[0]
	if res.TotalVMSeconds != 25 || res.ExecSeconds != 10 {
		t.Fatalf("预期存活 25s、执行 10s，实际 %+v", res)
	}
	wantCost := 3.60 * (60.0 / 3600.0)
	if math.Abs(res.EstimatedCostUSD-wantCost) > 1e-9 {
		t.Fatalf("应按 60s 最低计费 %.6f，实际 %.6f", wantCost, res.EstimatedCostUSD)
	}
}

func TestSimulateReplay_ConcurrencyAndUnschedulableSafety(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	tpl := linuxTemplate(10, 1, "linux-4c", 4, 8, 1, false, 0.36)
	tpl.EstimatedBoot = 30 * time.Second
	tpl.MaxInstances = 5
	linuxReq := testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)
	winReq := testReq("windows/amd64", workflow.ExecutorHost, 4, 8, withCap(workflow.CapMSVC))

	jobs := []ReplayJob{
		{ID: 1, RepoID: 1, RunID: 1, QueuedAt: base, Duration: 60 * time.Second, Req: linuxReq, MatrixGroup: "0:test", MatrixMaxParallel: 1},
		{ID: 2, RepoID: 1, RunID: 1, QueuedAt: base, Duration: 60 * time.Second, Req: linuxReq, MatrixGroup: "0:test", MatrixMaxParallel: 1},
		{ID: 3, RepoID: 1, RunID: 2, QueuedAt: base, Duration: 60 * time.Second, Req: winReq},
	}

	report := SimulateReplay(ReplayInput{
		WindowStart:        base,
		WindowEnd:          base.Add(30 * time.Minute),
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 5)},
		Templates:          []TemplateSnapshot{tpl},
		Jobs:               jobs,
		RepoMaxConcurrency: map[int64]int{1: 1},
		Scenarios:          []ReplayScenario{{Policy: ScalePolicyFast, FastIdleSeconds: 30}},
		GlobalMaxInstances: 5,
	})
	res := report.Results[0]
	if res.Launches != 1 {
		t.Fatalf("受仓库/矩阵并发上限 1 约束且 Windows 无匹配模板，应仅启动 1 台 Linux 实例，实际 %d", res.Launches)
	}
	if res.ExecSeconds != 120 {
		t.Fatalf("2 个 Linux 任务应串行在同一台实例执行合计 120s，实际 %d", res.ExecSeconds)
	}
}

type replayFixture struct {
	provID int64
	tplID  int64
	permID int64
	repoID int64
	j1     int64
	j2     int64
}

func seedReplayWorkloadFixture(t *testing.T, s *Store, db *store.DB, base time.Time) replayFixture {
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

	prov, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-replay", Kind: "gcp", Enabled: true, MaxInstances: 6, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true,
		HourlyCostUSD: 0.24, DiskGBMonthlyUSD: 0.10, MinBillingSeconds: 60,
		MaxInstances: 6, QueueGraceSeconds: 45,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"],"disk_size_gb":50}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	for i, bootSec := range []int{35, 45, 55} {
		cAt := base.Add(-time.Duration(3-i) * time.Hour)
		bAt := cAt.Add(time.Duration(bootSec) * time.Second)
		mustExec(`INSERT INTO cloud_instances (provider_id, template_id, name, zone, state, created_at, booted_at, terminated_at)
			VALUES ($1, $2, $3, 'us-central1-a', 'terminated', $4, $5, $6)`,
			prov.ID, tpl.ID, fmt.Sprintf("replay-boot-%d", i), cAt, bAt, bAt.Add(time.Minute))
	}

	capJSON, err := json.Marshal(store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: 8 * testGiB},
		MaxJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	permID := mustQueryID(`INSERT INTO runners (name, public_key, state) VALUES ('perm-replay', '\x01', 'active') RETURNING id`)
	mustExec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', false, false, ARRAY['linux/amd64'], ARRAY['oci'], $2)`, permID, capJSON)
	ephID := mustQueryID(`INSERT INTO runners (name, public_key, state) VALUES ('eph-replay', '\x02', 'active') RETURNING id`)
	mustExec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', true, true, ARRAY['linux/amd64'], ARRAY['oci'], $2)`, ephID, capJSON)

	const repoID = int64(5001)
	mustExec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'demo', 'https://example.invalid/acme/demo.git', 3)`, repoID)
	run1ID := mustQueryID(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha1', 'webhook', 'replay-r1', 'succeeded') RETURNING id`, repoID)
	run2ID := mustQueryID(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha2', 'webhook', 'replay-r2', 'succeeded') RETURNING id`, repoID)

	specMatrix := json.RawMessage(`{"cpu":4,"memory_bytes":8589934592,"max_parallel":2}`)
	j1 := mustQueryID(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, priority, queued_at)
		VALUES ('normal', $1, 0, 'test-1', 'test', 'test 1', $2, 'linux/amd64', 'oci', 'succeeded', 2, $3) RETURNING id`,
		run1ID, specMatrix, base.Add(10*time.Minute))
	j2 := mustQueryID(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, priority, queued_at)
		VALUES ('normal', $1, 0, 'test-2', 'test', 'test 2', $2, 'linux/amd64', 'oci', 'succeeded', 1, $3) RETURNING id`,
		run2ID, specMatrix, base.Add(11*time.Minute))
	jOut := mustQueryID(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 0, 'old', 'old', 'old', $2, 'linux/amd64', 'oci', 'succeeded', $3) RETURNING id`,
		run1ID, specMatrix, base.Add(-10*time.Minute))
	jPub := mustQueryID(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('publish', $1, 0, 'pub', 'pub', 'pub', $2, 'linux/amd64', 'oci', 'succeeded', $3) RETURNING id`,
		run1ID, specMatrix, base.Add(12*time.Minute))

	mustExec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES
			($1, 1, $5, 'r1-1', 'failed', $6::timestamptz, $6::timestamptz + interval '30 seconds'),
			($1, 2, $5, 'r1-2', 'succeeded', $6::timestamptz + interval '1 minute', $6::timestamptz + interval '3 minutes'),
			($2, 1, $5, 'r2-1', 'succeeded', $6::timestamptz + interval '2 minutes', $6::timestamptz + interval '4 minutes'),
			($3, 1, $5, 'r3-1', 'succeeded', $6::timestamptz - interval '20 minutes', $6::timestamptz - interval '19 minutes'),
			($4, 1, $5, 'r4-1', 'succeeded', $6::timestamptz + interval '3 minutes', $6::timestamptz + interval '4 minutes')`,
		j1, j2, jOut, jPub, permID, base.Add(10*time.Minute))

	return replayFixture{provID: prov.ID, tplID: tpl.ID, permID: permID, repoID: repoID, j1: j1, j2: j2}
}

func TestLoadReplayWorkload_Postgres(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	base := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	since := base
	until := base.Add(2 * time.Hour)
	fx := seedReplayWorkloadFixture(t, s, db, base)

	wl, err := LoadReplayWorkload(ctx, db, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(wl.Providers) != 1 || wl.Providers[0].ID != fx.provID {
		t.Fatalf("云账号快照不符：%+v", wl.Providers)
	}
	if len(wl.Templates) != 1 || wl.Templates[0].ID != fx.tplID ||
		wl.Templates[0].EstimatedBoot != 45*time.Second || wl.Templates[0].BootDiskSizeGB != 50 ||
		wl.Templates[0].MinBillingSeconds != 60 {
		t.Fatalf("模板快照不符：%+v", wl.Templates)
	}
	if len(wl.PermanentRunners) != 1 || wl.PermanentRunners[0].ID != fx.permID {
		t.Fatalf("常驻机快照应仅包含非临时机：%+v", wl.PermanentRunners)
	}
	if wl.RepoMaxConcurrency[fx.repoID] != 3 {
		t.Fatalf("仓库并发上限不符：%+v", wl.RepoMaxConcurrency)
	}
	if len(wl.Jobs) != 2 {
		t.Fatalf("应只加载窗内 2 条常规任务，实际 %d：%+v", len(wl.Jobs), wl.Jobs)
	}
	if wl.Jobs[0].ID != fx.j1 || wl.Jobs[0].Duration != 120*time.Second || wl.Jobs[0].MatrixMaxParallel != 2 || wl.Jobs[0].MatrixGroup != "0:test" {
		t.Fatalf("第 1 条回放任务不符：%+v", wl.Jobs[0])
	}
	if wl.Jobs[1].ID != fx.j2 || wl.Jobs[1].Duration != 120*time.Second {
		t.Fatalf("第 2 条回放任务不符：%+v", wl.Jobs[1])
	}

	report := SimulateReplay(wl.ToInput([]ReplayScenario{
		{Policy: ScalePolicyFrugal, FastIdleSeconds: 60},
		{Policy: ScalePolicyFast, FastIdleSeconds: 60},
	}, 6))
	if report.JobsCount != 2 || report.RunsCount != 2 || len(report.Results) != 2 {
		t.Fatalf("端到端回放报告异常：%+v", report)
	}
	if report.Results[1].Launches < report.Results[0].Launches {
		t.Fatalf("fast 扩容次数不应低于 frugal：frugal=%+v fast=%+v", report.Results[0], report.Results[1])
	}
	if _, err := LoadReplayWorkload(ctx, db, until, since); err == nil {
		t.Fatal("since >= until 应返回错误")
	}
}

func TestSimulateReplayZeroDurationConvergenceAndBilling(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	tpl := linuxTemplate(1, 1, "linux-4c", 4, 8, 1, true, 0.08)
	tpl.EstimatedBoot = 30 * time.Second
	tpl.MinBillingSeconds = 60

	in := ReplayInput{
		WindowStart:        base,
		WindowEnd:          base.Add(30 * time.Minute),
		GlobalMaxInstances: 4,
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
		Templates:          []TemplateSnapshot{tpl},
		RepoMaxConcurrency: map[int64]int{1: 1},
		Jobs: []ReplayJob{
			{
				ID:       1,
				RepoID:   1,
				RunID:    10,
				Workflow: "ci.yml",
				JobName:  "instant-a",
				QueuedAt: base,
				Duration: 0,
				Req:      testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
			},
			{
				ID:       2,
				RepoID:   1,
				RunID:    11,
				Workflow: "ci.yml",
				JobName:  "instant-b",
				QueuedAt: base,
				Duration: 0,
				Req:      testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
			},
		},
		Scenarios: []ReplayScenario{
			{Policy: ScalePolicyBalanced, FastIdleSeconds: 45},
		},
	}

	report := SimulateReplay(in)
	if len(report.Results) != 1 {
		t.Fatalf("应返回 1 组场景结果，实际 %d", len(report.Results))
	}
	res := report.Results[0]
	if res.JobsTotal != 2 {
		t.Fatalf("JobsTotal = %d，应为 2", res.JobsTotal)
	}
	if res.Launches != 1 {
		t.Fatalf("同刻串行零耗时任务应仅拉起 1 台临时机复用完成，实际 Launches=%d", res.Launches)
	}
	if res.TotalVMSeconds < 75 {
		t.Fatalf("临时机未正常完成并计入开机时长：TotalVMSeconds=%d", res.TotalVMSeconds)
	}
	if res.EstimatedCostUSD <= 0 {
		t.Fatalf("临时机未正常计入估算成本：EstimatedCostUSD=%f", res.EstimatedCostUSD)
	}
	if res.QueueWaitP50Sec != 30 || res.QueueWaitP95Sec != 30 {
		t.Fatalf("两个同刻零耗时任务均应在冷启动 30s 后立刻被串行消化：P50=%v P95=%v", res.QueueWaitP50Sec, res.QueueWaitP95Sec)
	}
	if res.CompletionP50Sec != 30 || res.CompletionP95Sec != 30 {
		t.Fatalf("Completion P50/P95 应均为 30s，实际 P50=%v P95=%v", res.CompletionP50Sec, res.CompletionP95Sec)
	}
}

func TestSimulateReplayNominalTierAndStrictConsistency(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)

	t4c8g := linuxTemplate(31, 1, "linux-4c8g-nom", 4, 8, 1, true, 0.36)
	t4c8g.NominalCapacity = true
	t4c8g.EstimatedBoot = 30 * time.Second
	t4c8g.MinBillingSeconds = 60

	t8c16g := linuxTemplate(32, 1, "linux-8c16g-nom", 8, 16, 1, true, 3.60)
	t8c16g.NominalCapacity = true
	t8c16g.EstimatedBoot = 30 * time.Second
	t8c16g.MinBillingSeconds = 60

	run := func(strict bool) ReplayScenarioResult {
		req := testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)
		req.StrictResources = strict
		rep := SimulateReplay(ReplayInput{
			WindowStart:        base,
			WindowEnd:          base.Add(30 * time.Minute),
			GlobalMaxInstances: 4,
			Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
			Templates:          []TemplateSnapshot{t4c8g, t8c16g},
			Jobs: []ReplayJob{{
				ID: 1, RepoID: 1, RunID: 1, Workflow: "ci.yml", JobName: "build",
				QueuedAt: base, Duration: 10 * time.Minute, Req: req,
			}},
			Scenarios: []ReplayScenario{{Policy: ScalePolicyBalanced, FastIdleSeconds: 60}},
		})
		return rep.Results[0]
	}

	nomRes := run(false)
	strictRes := run(true)
	if nomRes.Launches != 1 || strictRes.Launches != 1 {
		t.Fatalf("均应拉起 1 台临时机：nom=%+v strict=%+v", nomRes, strictRes)
	}
	// 8C16G 单价为 4C8G 的 10 倍，以此验证非严格走 4C8G、严格走 8C16G。
	if nomRes.EstimatedCostUSD*5 >= strictRes.EstimatedCostUSD {
		t.Fatalf("非严格 4C8G 应选低价 4C8G 模板而严格 4C8G 应升档 8C16G：nomCost=%f strictCost=%f",
			nomRes.EstimatedCostUSD, strictRes.EstimatedCostUSD)
	}
}

func TestLoadReplayWorkloadNominalAndStrict_Postgres(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)

	prov, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-replay-nom", Kind: "gcp", Enabled: true, MaxInstances: 4, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c8g-nom", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.12, MaxInstances: 4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"],"disk_size_gb":50}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	const repoID = int64(5099)
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES ($1, 1, 1, 'acme', 'nom', 'https://example.invalid/acme/nom.git')`, repoID); err != nil {
		t.Fatal(err)
	}
	var runID, jobID, runnerID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ('r-nom-replay', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha', 'webhook', 'replay-nom-1', 'succeeded') RETURNING id`, repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 0, 'strict-job', 'strict-job', 'strict-job', '{"cpu":4,"memory_bytes":8589934592,"resources_strict":true}', 'linux/amd64', 'oci', 'succeeded', $2) RETURNING id`,
		runID, base.Add(time.Minute)).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-1', 'succeeded', $3, $4)`, jobID, runnerID, base.Add(2*time.Minute), base.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	wl, err := LoadReplayWorkload(ctx, db, base, base.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(wl.Templates) != 1 || wl.Templates[0].ID != tpl.ID || !wl.Templates[0].NominalCapacity {
		t.Fatalf("LoadReplayWorkload 未透传 NominalCapacity：%+v", wl.Templates)
	}
	if len(wl.Jobs) != 1 || !wl.Jobs[0].Req.StrictResources {
		t.Fatalf("LoadReplayWorkload 未透传 resources_strict：%+v", wl.Jobs)
	}
}

func TestSimulateReplay_UncoveredJobsAndFixedWorkloadComparison(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t2c := linuxTemplate(1, 1, "linux-2c4g", 2, 4, 1, true, 0.06)
	t2c.NominalCapacity = true
	t2c.MaxInstances = 1
	t2c.EstimatedBoot = 60 * time.Second
	t2c.MinBillingSeconds = 60
	t2c.QueueGrace = 0

	t4c := linuxTemplate(2, 1, "linux-4c8g", 4, 8, 1, true, 0.12)
	t4c.NominalCapacity = true
	t4c.MaxInstances = 1
	t4c.EstimatedBoot = 60 * time.Second
	t4c.MinBillingSeconds = 60
	t4c.QueueGrace = 0

	t8c := linuxTemplate(3, 1, "linux-8c16g", 8, 16, 1, true, 0.24)
	t8c.NominalCapacity = true
	t8c.MaxInstances = 1
	t8c.EstimatedBoot = 60 * time.Second
	t8c.MinBillingSeconds = 60
	t8c.QueueGrace = 0

	// 固定工作负载：包含 8C16G 大任务、4C8G 中任务、2C4G 短/长任务以及一个无匹配模板的 Windows 任务。
	fixedJobs := []ReplayJob{
		{ID: 1, RepoID: 1, RunID: 1, Workflow: "ci.yml", JobName: "heavy", QueuedAt: base, Duration: 240 * time.Second, Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16)},
		{ID: 2, RepoID: 1, RunID: 1, Workflow: "ci.yml", JobName: "lint", QueuedAt: base, Duration: 30 * time.Second, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
		{ID: 3, RepoID: 1, RunID: 2, Workflow: "ci.yml", JobName: "build", QueuedAt: base.Add(15 * time.Minute), Duration: 240 * time.Second, Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)},
		{ID: 4, RepoID: 1, RunID: 2, Workflow: "ci.yml", JobName: "unit", QueuedAt: base.Add(15 * time.Minute), Duration: 240 * time.Second, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
		{ID: 5, RepoID: 1, RunID: 3, Workflow: "ci.yml", JobName: "win", QueuedAt: base.Add(20 * time.Minute), Duration: 60 * time.Second, Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8, withCap(workflow.CapMSVC))},
	}

	// 单档 4C8G 无法覆盖 8C16G 与 Windows 任务：必须准确暴露 UncoveredJobs=2，避免因漏算而误判费用偏低。
	singleTier := SimulateReplay(ReplayInput{
		WindowStart:        base,
		WindowEnd:          base.Add(time.Hour),
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
		Templates:          []TemplateSnapshot{t4c},
		Jobs:               fixedJobs,
		Scenarios:          []ReplayScenario{{Policy: ScalePolicyBalanced, FastIdleSeconds: 60}},
		GlobalMaxInstances: 3,
	})
	stRes := singleTier.Results[0]
	if stRes.UncoveredJobs != 2 {
		t.Fatalf("单档 4C8G 应暴露 2 个未覆盖任务（8C16G 与 Windows），实际 UncoveredJobs=%d", stRes.UncoveredJobs)
	}
	if !strings.Contains(stRes.DecisionSummary, "未覆盖 2 个任务") {
		t.Fatalf("决策摘要应包含未覆盖任务数，实际 %q", stRes.DecisionSummary)
	}

	// 三档 2C/4C/8C 覆盖全部 Linux 任务（仅 Windows 1 个未覆盖）：Run 1 短 2C 复用 8C，Run 2 长 2C 并行加速。
	threeTier := SimulateReplay(ReplayInput{
		WindowStart:        base,
		WindowEnd:          base.Add(time.Hour),
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
		Templates:          []TemplateSnapshot{t2c, t4c, t8c},
		Jobs:               fixedJobs,
		Scenarios:          []ReplayScenario{{Policy: ScalePolicyBalanced, FastIdleSeconds: 60}},
		GlobalMaxInstances: 3,
	})
	ttRes := threeTier.Results[0]
	if ttRes.UncoveredJobs != 1 {
		t.Fatalf("三档配置应仅剩 1 个 Windows 未覆盖任务，实际 UncoveredJobs=%d", ttRes.UncoveredJobs)
	}
	if ttRes.SerialReuses < 1 {
		t.Fatalf("Run 1 的 30s 短 2C 任务应串行复用 8C16G，实际 SerialReuses=%d", ttRes.SerialReuses)
	}
	if ttRes.ParallelLaunches < 1 || ttRes.EstimatedSavedSeconds <= 0 {
		t.Fatalf("Run 2 的 240s 2C 任务应并行加开并记录省时，实际 parallel=%d saved=%.1f",
			ttRes.ParallelLaunches, ttRes.EstimatedSavedSeconds)
	}
	if ttRes.BatchCompletionP50Sec <= 0 || ttRes.BatchCompletionP95Sec < ttRes.BatchCompletionP50Sec {
		t.Fatalf("整批完成 P50/P95 异常：P50=%.1f P95=%.1f", ttRes.BatchCompletionP50Sec, ttRes.BatchCompletionP95Sec)
	}
}

func TestBuildReplayDurationEstimatesFourLevels(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC)
	req := testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)

	jobs := []ReplayJob{
		{ID: 1, RepoID: 10, RunID: 1, Workflow: "ci.yml", JobName: "build", MachineSpec: "e2-standard-2", QueuedAt: base, Duration: 200 * time.Second, Req: req},
		{ID: 2, RepoID: 10, RunID: 2, Workflow: "ci.yml", JobName: "build", MachineSpec: "e2-standard-2", QueuedAt: base, Duration: 220 * time.Second, Req: req},
		{ID: 3, RepoID: 10, RunID: 3, Workflow: "ci.yml", JobName: "build", MachineSpec: "e2-standard-2", QueuedAt: base, Duration: 240 * time.Second, Req: req},
		{ID: 4, RepoID: 10, RunID: 4, Workflow: "ci.yml", JobName: "build", MachineSpec: "e2-standard-8", QueuedAt: base, Duration: 80 * time.Second, Req: req},
		{ID: 5, RepoID: 10, RunID: 5, Workflow: "ci.yml", JobName: "build", MachineSpec: "e2-standard-8", QueuedAt: base, Duration: 90 * time.Second, Req: req},
	}
	est := buildReplayDurationEstimates(jobs)

	// Level 1：e2-standard-2 样本数 >= 3 命中专属 P50 (220s)
	if got := est.forJob(jobDurationKey{repoID: 10, workflow: "ci.yml", jobName: "build", platform: "linux/amd64"}, "e2-standard-2"); got != 220*time.Second {
		t.Fatalf("Level 1 机型 P50 = %s，期望 220s", got)
	}
	// e2-standard-8 仅 2 条样本，不足 3 条回退 Level 2 全部样本 P50 (200s)
	if got := est.forJob(jobDurationKey{repoID: 10, workflow: "ci.yml", jobName: "build", platform: "linux/amd64"}, "e2-standard-8"); got != 200*time.Second {
		t.Fatalf("Level 2 回退 P50 = %s，期望 200s", got)
	}
	// 新 job 回退 Level 3 (repo, platform) P50 (200s)
	if got := est.forJob(jobDurationKey{repoID: 10, workflow: "ci.yml", jobName: "new-job", platform: "linux/amd64"}, "e2-standard-2"); got != 200*time.Second {
		t.Fatalf("Level 3 仓库+平台 P50 = %s，期望 200s", got)
	}
	// 完全无样本的仓库/平台回退 Level 4 默认兜底 120s
	if got := est.forJob(jobDurationKey{repoID: 99, workflow: "ci.yml", jobName: "unknown", platform: "linux/arm64"}, "c4a-standard-4"); got != defaultEstimatedJobDuration {
		t.Fatalf("Level 4 默认兜底 = %s，期望 %s", got, defaultEstimatedJobDuration)
	}
}

func TestSimulateReplay_SerialReuseClearedWhenLaterLaunched(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)

	t4c := linuxTemplate(1, 1, "linux-4c8g", 4, 8, 1, false, 0.12)
	t4c.MaxInstances = 2
	t4c.EstimatedBoot = 60 * time.Second
	t4c.QueueGrace = 0

	// 常驻 4C8G 在 t=0 接下 240s 的 job 1：
	// - t=150s：job 2 (240s) 到达，常驻机剩余 90s，单开仅省 30s < 60s → job 2 进入 SerialReuseJobIDs；
	// - t=160s：job 3 (240s) 到达，批次尾长变长触发以 job 2 为锚点拉起新机（act.JobIDs=[2]），job 2 必须从 serialReusedJobs 剔除；
	// 最终仅 job 3 计入 SerialReuses（等于 1，而非把 job 2 重复计为 2）。
	req := testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)
	jobs := []ReplayJob{
		{ID: 1, RepoID: 1, RunID: 1, Workflow: "ci.yml", JobName: "build", QueuedAt: base, Duration: 240 * time.Second, Req: req},
		{ID: 2, RepoID: 1, RunID: 2, Workflow: "ci.yml", JobName: "build", QueuedAt: base.Add(150 * time.Second), Duration: 240 * time.Second, Req: req},
		{ID: 3, RepoID: 1, RunID: 3, Workflow: "ci.yml", JobName: "build", QueuedAt: base.Add(160 * time.Second), Duration: 240 * time.Second, Req: req},
	}

	rep := SimulateReplay(ReplayInput{
		WindowStart:        base,
		WindowEnd:          base.Add(time.Hour),
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 2)},
		Templates:          []TemplateSnapshot{t4c},
		PermanentRunners:   []RunnerSnapshot{linuxPerm(10, 4, 8, 1)},
		Jobs:               jobs,
		Scenarios:          []ReplayScenario{{Policy: ScalePolicyBalanced, FastIdleSeconds: 60}},
		GlobalMaxInstances: 2,
	})
	res := rep.Results[0]
	if res.UncoveredJobs != 0 {
		t.Fatalf("期望零未覆盖任务，实际 %d", res.UncoveredJobs)
	}
	if res.Launches != 1 {
		t.Fatalf("期望拉起 1 台并行机，实际 Launches=%d", res.Launches)
	}
	if res.SerialReuses != 1 {
		t.Fatalf("job 2 后续触发扩容后应从串行复用集合剔除，仅余 job 3 计为 SerialReuses=1，实际 %d", res.SerialReuses)
	}
}
