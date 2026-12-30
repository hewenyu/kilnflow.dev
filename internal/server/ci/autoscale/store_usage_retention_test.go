package autoscale

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestStoreMonthlyUsageIdempotentAndConcurrent(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-1", Spot: true, HourlyCostUSD: 0.36, TriggerReason: TriggerOverflow,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: inst1.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: "gcp", TemplateName: "linux-4c", RuntimeSeconds: 600,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("非终态实例结算应返回 ErrInvalidTransition，实际 %v", err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst1.ID, "preempted", time.Now()); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	var reportedCount atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			rep, rerr := s.RecordMonthlyUsage(ctx, UsageReportInput{
				InstanceID: inst1.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: "gcp", TemplateName: "linux-4c",
				Preempted: true, JobsExecuted: 2, RuntimeSeconds: 1800,
			})
			if rerr != nil {
				errs <- rerr
				return
			}
			if rep {
				reportedCount.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for rerr := range errs {
		t.Fatalf("并发结算报错：%v", rerr)
	}
	if reportedCount.Load() != 1 {
		t.Fatalf("并发结算应严格成功 1 次，实际 %d 次", reportedCount.Load())
	}

	inst2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-2", Spot: true, HourlyCostUSD: 0.36, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceFailedAt(ctx, inst2.ID, "boot_timeout", "未在时限内上线", time.Now()); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: inst2.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: "gcp", TemplateName: "linux-4c", RuntimeSeconds: 600,
	})
	if err != nil || !rep {
		t.Fatalf("第二台实例结算失败：rep=%v err=%v", rep, err)
	}

	rows, err := s.ListMonthlyUsage(ctx, "2026-12")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListMonthlyUsage 异常：rows=%+v err=%v", rows, err)
	}
	u := rows[0]
	if u.Launches != 2 || u.Failures != 1 || u.Preemptions != 1 || u.JobsExecuted != 2 || u.RuntimeSeconds != 2400 || math.Abs(u.EstimatedCostUSD-0.24) > 1e-6 {
		t.Fatalf("月度汇总值不符：%+v", u)
	}
}

func assertStoreUsageBreakdown(t *testing.T, u MonthlyUsage, wantComp, wantLic, wantDisk, wantIP, wantTotal float64) {
	t.Helper()
	if math.Abs(u.ComputeCostUSD-wantComp) > 1e-9 ||
		math.Abs(u.LicenseCostUSD-wantLic) > 1e-9 ||
		math.Abs(u.DiskCostUSD-wantDisk) > 1e-9 ||
		math.Abs(u.IPCostUSD-wantIP) > 1e-9 ||
		math.Abs(u.EstimatedCostUSD-wantTotal) > 1e-9 {
		t.Fatalf("拆项费用不符：got=(comp=%v lic=%v disk=%v ip=%v total=%v) want=(%v %v %v %v %v)",
			u.ComputeCostUSD, u.LicenseCostUSD, u.DiskCostUSD, u.IPCostUSD, u.EstimatedCostUSD,
			wantComp, wantLic, wantDisk, wantIP, wantTotal)
	}
}

func TestStoreCostBreakdownMinBillingAndImmutableSnapshot(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-cost", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		in   TemplateInput
	}{
		{"负授权单价", TemplateInput{ProviderID: p.ID, Name: "bad-lic", CPU: 4, MemoryBytes: 8 * testGiB, OSLicensePerVCPUHourlyUSD: -0.01}},
		{"负盘月单价", TemplateInput{ProviderID: p.ID, Name: "bad-disk", CPU: 4, MemoryBytes: 8 * testGiB, DiskGBMonthlyUSD: -0.01}},
		{"负 IP 单价", TemplateInput{ProviderID: p.ID, Name: "bad-ip", CPU: 4, MemoryBytes: 8 * testGiB, EphemeralIPHourlyUSD: -0.01}},
		{"负最低计费秒", TemplateInput{ProviderID: p.ID, Name: "bad-min", CPU: 4, MemoryBytes: 8 * testGiB, MinBillingSeconds: -1}},
	} {
		if _, err := s.CreateTemplate(ctx, tc.in); err == nil {
			t.Errorf("%s 应被拦截", tc.name)
		}
	}

	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID:                p.ID,
		Name:                      "win-4c",
		CPU:                       4,
		MemoryBytes:               16 * testGiB,
		MaxJobs:                   1,
		Spot:                      true,
		HourlyCostUSD:             0.18,
		OSLicensePerVCPUHourlyUSD: 0.046,
		DiskGBMonthlyUSD:          0.10,
		EphemeralIPHourlyUSD:      0.005,
		MinBillingSeconds:         60,
		MaxInstances:              2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tpl.OSLicensePerVCPUHourlyUSD != 0.046 || tpl.DiskGBMonthlyUSD != 0.10 || tpl.EphemeralIPHourlyUSD != 0.005 || tpl.MinBillingSeconds != 60 {
		t.Fatalf("模板计费字段回读不符：%+v", tpl)
	}

	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "win-short-15s", Spot: true,
		CPU: 4, BootDiskSizeGB: 100, HourlyCostUSD: 0.18, OSLicensePerVCPUHourlyUSD: 0.046,
		DiskGBMonthlyUSD: 0.10, EphemeralIPHourlyUSD: 0.005, MinBillingSeconds: 60, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if inst1.CPU != 4 || inst1.BootDiskSizeGB != 100 || inst1.MinBillingSeconds != 60 {
		t.Fatalf("实例单价快照落库不符：%+v", inst1)
	}

	// 建机后修改模板价格，历史实例账单仍使用不可变快照。
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: p.ID, Name: "win-4c", CPU: 8, MemoryBytes: 32 * testGiB, MaxJobs: 1, Spot: true,
		HourlyCostUSD: 9.99, OSLicensePerVCPUHourlyUSD: 9.99, DiskGBMonthlyUSD: 9.99, EphemeralIPHourlyUSD: 9.99,
		MinBillingSeconds: 0, MaxInstances: 2,
	}, false); err != nil {
		t.Fatal(err)
	}

	if _, err := s.FinalizeTerminatedInstance(ctx, inst1.ID, "idle", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: inst1.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: "gcp-cost", TemplateName: "win-4c",
		JobsExecuted: 1, RuntimeSeconds: 15, ExecSeconds: 10,
	}); err != nil || !rep {
		t.Fatalf("RecordMonthlyUsage 失败：rep=%v err=%v", rep, err)
	}

	wantCompute := 0.18 * 60.0 / 3600.0
	wantLicense := 4.0 * 0.046 * 60.0 / 3600.0
	wantDisk := 100.0 * 0.10 * 60.0 / (30.0 * 86400.0)
	wantIP := 0.005 * 60.0 / 3600.0
	wantTotal := wantCompute + wantLicense + wantDisk + wantIP

	rows, err := s.ListMonthlyUsage(ctx, "2026-12")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListMonthlyUsage 异常：rows=%+v err=%v", rows, err)
	}
	if rows[0].RuntimeSeconds != 15 || rows[0].ExecSeconds != 10 {
		t.Fatalf("RuntimeSeconds/ExecSeconds 不符：%+v", rows[0])
	}
	assertStoreUsageBreakdown(t, rows[0], wantCompute, wantLicense, wantDisk, wantIP, wantTotal)
}

func TestStoreCostBreakdownZeroRuntimeAndLegacyCompat(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	// 创建即失败（runtimeSec=0）即便 MinBillingSeconds=60 费用也为 0。
	instZero, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "win-create-failed", Spot: true,
		CPU: 4, BootDiskSizeGB: 100, HourlyCostUSD: 0.18, OSLicensePerVCPUHourlyUSD: 0.046,
		DiskGBMonthlyUSD: 0.10, EphemeralIPHourlyUSD: 0.005, MinBillingSeconds: 60, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceFailedAt(ctx, instZero.ID, "create_failed", "quota", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: instZero.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: p.Name, TemplateName: tpl.Name, Failed: true,
	}); err != nil || !rep {
		t.Fatalf("create_failed 实例结算失败：rep=%v err=%v", rep, err)
	}

	// 向后兼容：调用方显式传 EstimatedCostUSD 且未填分项时计入 compute_cost_usd。
	instLegacy, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "win-legacy-cost", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, instLegacy.ID, "idle", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: instLegacy.ID, Month: "2026-12", ProviderKind: "gcp", ProviderName: p.Name, TemplateName: tpl.Name,
		RuntimeSeconds: 300, EstimatedCostUSD: 0.42,
	}); err != nil || !rep {
		t.Fatalf("兼容旧 EstimatedCostUSD 结算失败：rep=%v err=%v", rep, err)
	}

	rows, err := s.ListMonthlyUsage(ctx, "2026-12")
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	if rows[0].Launches != 2 || rows[0].Failures != 1 || rows[0].RuntimeSeconds != 300 {
		t.Fatalf("累计计数不符：%+v", rows[0])
	}
	assertStoreUsageBreakdown(t, rows[0], 0.42, 0, 0, 0, 0.42)
}

func runConcurrentCacheDiskBilling(t *testing.T, s *Store, in CacheDiskUsageReportInput, workers int) int32 {
	t.Helper()
	var reportedCount atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			rep, rerr := s.RecordCacheDiskMonthlyUsage(t.Context(), in)
			if rerr != nil {
				errs <- rerr
				return
			}
			if rep {
				reportedCount.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for rerr := range errs {
		t.Fatalf("并发结算缓存盘报错：%v", rerr)
	}
	return reportedCount.Load()
}

func TestStoreCacheDiskMonthlyUsageIdempotentAndConcurrent(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-disk-bill", 100)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-disk-bill", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-bill-1", SizeGB: 100, DiskType: "pd-balanced", DiskGBMonthlyUSD: 0.10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if disk.DiskGBMonthlyUSD != 0.10 || disk.BilledReported {
		t.Fatalf("缓存盘单价快照或初始 billed_reported 不符：%+v", disk)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "projects/p/zones/us-central1-a/disks/kiln-cache-bill-1"); err != nil {
		t.Fatal(err)
	}

	reportIn := CacheDiskUsageReportInput{
		DiskID: disk.ID, Month: "2026-12", ProviderKind: p.Kind, ProviderName: p.Name, TemplateName: tpl.Name, Spot: true,
	}
	if _, err := s.RecordCacheDiskMonthlyUsage(ctx, reportIn); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("非终态缓存盘结算应返回 ErrInvalidTransition，实际 %v", err)
	}

	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	deletedAt := createdAt.Add(15 * 24 * time.Hour)
	if _, err := db.Exec(ctx, `UPDATE cloud_cache_disks SET created_at=$2 WHERE id=$1`, disk.ID, createdAt); err != nil {
		t.Fatal(err)
	}
	if err := s.DetachCacheDiskForDeleting(ctx, disk.ID, "us-central1-a", "projects/p/zones/us-central1-a/disks/kiln-cache-bill-1", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkCacheDiskDeleted(ctx, disk.ID, "done", deletedAt); err != nil {
		t.Fatal(err)
	}

	if unbilled, err := s.ListUnbilledTerminalCacheDisks(ctx); err != nil || len(unbilled) != 1 || unbilled[0].ID != disk.ID {
		t.Fatalf("ListUnbilledTerminalCacheDisks 异常：%+v err=%v", unbilled, err)
	}
	if got := runConcurrentCacheDiskBilling(t, s, reportIn, 8); got != 1 {
		t.Fatalf("缓存盘并发结算应严格成功 1 次，实际 %d 次", got)
	}

	rows, err := s.ListMonthlyUsage(ctx, "2026-12")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListMonthlyUsage 异常：rows=%+v err=%v", rows, err)
	}
	u := rows[0]
	if u.Launches != 0 || u.Failures != 0 || u.Preemptions != 0 || u.JobsExecuted != 0 || u.RuntimeSeconds != 0 || u.ExecSeconds != 0 {
		t.Fatalf("缓存盘入账不应修改实例计数器：%+v", u)
	}
	assertStoreUsageBreakdown(t, u, 0, 0, 5.0, 0, 5.0)

	var noRefID int64
	if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, size_gb, disk_type, disk_gb_monthly_usd, state, created_at, deleted_at, billed_reported
	) VALUES ($1,$2,'d-no-ref-fail',100,'pd-balanced',0.10,'failed',$3,$4,false) RETURNING id`,
		p.ID, tpl.ID, createdAt, deletedAt).Scan(&noRefID); err != nil {
		t.Fatal(err)
	}
	noRefIn := reportIn
	noRefIn.DiskID = noRefID
	if rep, err := s.RecordCacheDiskMonthlyUsage(ctx, noRefIn); err != nil || !rep {
		t.Fatalf("无 provider_ref 失败盘结算应翻标成功：rep=%v err=%v", rep, err)
	}
	if got, err := s.GetCacheDisk(ctx, noRefID); err != nil || !got.BilledReported {
		t.Fatalf("无 provider_ref 失败盘结算后应 billed_reported=true：%+v err=%v", got, err)
	}
	if rows, err = s.ListMonthlyUsage(ctx, "2026-12"); err != nil || len(rows) != 1 || math.Abs(rows[0].DiskCostUSD-5.0) > 1e-9 {
		t.Fatalf("无 provider_ref 失败盘不应增加费用：%+v err=%v", rows, err)
	}
}

func assertPurgedRunnerCleanup(t *testing.T, db *store.DB, runnerID, attID int64) {
	t.Helper()
	ctx := t.Context()
	var attRunnerID *int64
	var attRunnerName *string
	if err := db.QueryRow(ctx, `SELECT runner_id, runner_name FROM attempts WHERE id=$1`, attID).Scan(&attRunnerID, &attRunnerName); err != nil {
		t.Fatal(err)
	}
	if attRunnerID != nil || attRunnerName == nil || *attRunnerName != "eph-purgeable" {
		t.Fatalf("attempt 应回填 runner_name='eph-purgeable' 且 runner_id=NULL，实际 id=%v name=%v", attRunnerID, attRunnerName)
	}
	var count int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM runners WHERE id=$1`, runnerID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("可清理临时 Runner 应已删除，count=%d err=%v", count, err)
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM auth_nonces WHERE runner_id=$1`, runnerID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("auth_nonces 应已清理，count=%d err=%v", count, err)
	}
	var tokRunnerID *int64
	if err := db.QueryRow(ctx, `SELECT runner_id FROM enrollment_tokens WHERE token_hash='tok-purgeable'`).Scan(&tokRunnerID); err != nil || tokRunnerID != nil {
		t.Fatalf("enrollment_tokens.runner_id 应置为 NULL，实际 %v err=%v", tokRunnerID, err)
	}
}

func TestStorePurgeRetention(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	cutoff := time.Now().UTC().Add(-12 * time.Hour)
	oldTime := cutoff.Add(-time.Hour)
	newTime := cutoff.Add(time.Hour)
	p, tpl := mustCreateProviderAndTemplate(t, s)

	insertInst := func(name string, state InstanceState, billed bool, termAt *time.Time) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO cloud_instances (
			provider_id, template_id, name, state, billed_reported, terminated_at
		) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, p.ID, tpl.ID, name, state, billed, termAt).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldBilledID := insertInst("inst-old-billed", InstanceTerminated, true, &oldTime)
	oldFailedBilledID := insertInst("inst-old-failed", InstanceFailed, true, &oldTime)
	oldUnbilledID := insertInst("inst-old-unbilled", InstanceTerminated, false, &oldTime)
	recentBilledID := insertInst("inst-recent-billed", InstanceTerminated, true, &newTime)
	activeID := insertInst("inst-active", InstanceOnline, false, nil)

	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (501, 1, 1, 'o', 'r', 'x')`); err != nil {
		t.Fatal(err)
	}
	var runID int64
	if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES (501, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', 'run-1', 'active') RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	insertRunner := func(name, state string, ephemeral bool, archivedAt *time.Time) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ($1, '\x01', $2) RETURNING id`, name, state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO ci_runners (runner_id, ephemeral, archived_at) VALUES ($1,$2,$3)`, id, ephemeral, archivedAt); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertJobWithAttempt := func(key string, jobState store.JobState, runnerID int64) int64 {
		t.Helper()
		var jobID, attID int64
		if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, epoch)
			VALUES ('normal', $1, $2, $2, $2, '{}', 'linux/amd64', 'oci', $3, 1) RETURNING id`, runID, key, jobState).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id) VALUES ($1, 1, $2, '') RETURNING id`, jobID, runnerID).Scan(&attID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, jobID, attID); err != nil {
			t.Fatal(err)
		}
		return attID
	}

	purgeableRunner := insertRunner("eph-purgeable", store.RunnerRevoked, true, &oldTime)
	purgeableAtt := insertJobWithAttempt("done-job", store.JobSucceeded, purgeableRunner)
	if _, err := db.Exec(ctx, `INSERT INTO auth_nonces (runner_id, nonce) VALUES ($1, 'n1')`, purgeableRunner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO enrollment_tokens (token_hash, expires_at, runner_id) VALUES ('tok-purgeable', now(), $1)`, purgeableRunner); err != nil {
		t.Fatal(err)
	}

	busyRunner := insertRunner("eph-busy", store.RunnerRevoked, true, &oldTime)
	insertJobWithAttempt("running-job", store.JobRunning, busyRunner)
	activeEphRunner := insertRunner("eph-active", store.RunnerActive, true, &oldTime)
	recentEphRunner := insertRunner("eph-recent", store.RunnerRevoked, true, &newTime)
	permRunner := insertRunner("perm-revoked", store.RunnerRevoked, false, &oldTime)

	counts, err := s.Purge(ctx, cutoff)
	if err != nil {
		t.Fatalf("Purge 失败：%v", err)
	}
	if counts["cloud_instances"] != 2 || counts["ephemeral_runners"] != 1 {
		t.Fatalf("Purge 计数不符：%+v", counts)
	}

	for _, deletedID := range []int64{oldBilledID, oldFailedBilledID} {
		if _, err := s.GetInstance(ctx, deletedID); !errors.Is(err, ErrNotFound) {
			t.Errorf("过期已结算实例 %d 应已删除，实际 err=%v", deletedID, err)
		}
	}
	for _, keptID := range []int64{oldUnbilledID, recentBilledID, activeID} {
		if _, err := s.GetInstance(ctx, keptID); err != nil {
			t.Errorf("实例 %d 不应被删除，实际 err=%v", keptID, err)
		}
	}
	assertPurgedRunnerCleanup(t, db, purgeableRunner, purgeableAtt)

	for _, kept := range []int64{busyRunner, activeEphRunner, recentEphRunner, permRunner} {
		var count int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM runners WHERE id=$1`, kept).Scan(&count); err != nil || count != 1 {
			t.Errorf("Runner %d 不应被删除，count=%d err=%v", kept, count, err)
		}
	}
}

func assertZoneHealthCounts(t *testing.T, got ZoneHealth, zone string, stockout, preempt, success int, lastSuccess time.Time) {
	t.Helper()
	if got.Zone != zone || got.StockoutCount != stockout || got.PreemptCount != preempt || got.SuccessCount != success {
		t.Fatalf("%s 计数异常：%+v", zone, got)
	}
	if got.LastSuccessAt == nil || !got.LastSuccessAt.Equal(lastSuccess) {
		t.Fatalf("%s LastSuccessAt 异常：got=%v want=%v", zone, got.LastSuccessAt, lastSuccess)
	}
}

func TestStoreZoneHealthRecordingAnd24hDecay(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateProviderAndTemplate(t, s)
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	for _, fn := range []func() error{
		func() error { return s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", t0) },
		func() error { return s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(2*time.Hour)) },
		func() error { return s.RecordZonePreempt(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(3*time.Hour)) },
		func() error { return s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(4*time.Hour)) },
		func() error { return s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-b", t0.Add(4*time.Hour)) },
	} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}

	list, err := s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListZoneHealth = %+v err=%v", list, err)
	}
	assertZoneHealthCounts(t, list[0], "us-central1-a", 2, 1, 1, t0.Add(4*time.Hour))
	assertZoneHealthCounts(t, list[1], "us-central1-b", 0, 0, 1, t0.Add(4*time.Hour))

	// 超过 24h 窗口后再记录一次缺货、抢占与成功 -> 均自动重置旧计数为 1（不叠加旧计数）。
	afterWindow := t0.Add(29 * time.Hour)
	for _, fn := range []func() error{
		func() error { return s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", afterWindow) },
		func() error { return s.RecordZonePreempt(ctx, p.ID, tpl.ID, "us-central1-a", afterWindow) },
		func() error { return s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", afterWindow) },
	} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	list2, err := s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list2) != 2 {
		t.Fatalf("24h 衰减后 ListZoneHealth = %+v err=%v", list2, err)
	}
	assertZoneHealthCounts(t, list2[0], "us-central1-a", 1, 1, 1, afterWindow)
	if list2[0].LastStockoutAt == nil || !list2[0].LastStockoutAt.Equal(afterWindow) ||
		list2[0].LastPreemptAt == nil || !list2[0].LastPreemptAt.Equal(afterWindow) {
		t.Fatalf("窗口重置后最近故障时间应刷新为 %v：%+v", afterWindow, list2[0])
	}
}
