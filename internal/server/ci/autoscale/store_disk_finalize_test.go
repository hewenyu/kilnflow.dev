package autoscale

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func attachTestRunnerToInstance(t *testing.T, db *store.DB, instID int64, runnerName string) {
	t.Helper()
	ctx := t.Context()
	var rid int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, last_seen_at) VALUES ($1, '\x01', now()) RETURNING id`, runnerName).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE cloud_instances SET state='online', runner_id=$2 WHERE id=$1`, instID, rid); err != nil {
		t.Fatal(err)
	}
}

func TestStoreFinalizeTerminatedInstanceCreatingDisks(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-fin-creating", 100)
	termAt := time.Now().UTC().Truncate(time.Microsecond)

	// creating 盘 + 实例无 zone -> failed (deleted_at = termAt)。
	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-c1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	d1, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst1.ID, Name: "kiln-cache-fin-c1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst1.ID, "boot_timeout", termAt); err != nil {
		t.Fatal(err)
	}
	got1, err := s.GetCacheDisk(ctx, d1.ID)
	if err != nil || got1.State != CacheDiskFailed || got1.AttachedInstanceID != nil || got1.DeletedAt == nil || !got1.DeletedAt.Equal(termAt) {
		t.Fatalf("creating 且实例无 zone 应转 failed：%+v err=%v", got1, err)
	}

	// creating 盘 + 实例有 zone -> deleting（补全 zone 交由对账兜底）。
	inst2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-c2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceBooting(ctx, inst2.ID, "us-central1-a", "inst-ref-c2"); err != nil {
		t.Fatal(err)
	}
	d2, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst2.ID, Name: "kiln-cache-fin-c2", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst2.ID, "boot_timeout", termAt); err != nil {
		t.Fatal(err)
	}
	got2, err := s.GetCacheDisk(ctx, d2.ID)
	if err != nil || got2.State != CacheDiskDeleting || got2.AttachedInstanceID != nil || got2.Zone != "us-central1-a" {
		t.Fatalf("creating 且实例有 zone 应转 deleting 并补齐 zone：%+v err=%v", got2, err)
	}
}

func TestStoreFinalizeTerminatedInstanceAttachedAndToxicDisk(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-fin-toxic", 100)
	termAt := time.Now().UTC().Truncate(time.Microsecond)

	// 上线实例终止：清零 boot_failures、刷新 last_used_at、转 idle。
	instOn, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-on", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: instOn.ID, Name: "kiln-cache-fin-on", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "ref-fin-on"); err != nil {
		t.Fatal(err)
	}
	oldUsed := termAt.Add(-5 * time.Hour)
	if _, err := db.Exec(ctx, `UPDATE cloud_cache_disks SET boot_failures=1, last_used_at=$2 WHERE id=$1`, disk.ID, oldUsed); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, instOn.ID, "fin-on")
	if _, err := s.FinalizeTerminatedInstance(ctx, instOn.ID, "idle_timeout", termAt); err != nil {
		t.Fatal(err)
	}
	gotOn, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil || gotOn.State != CacheDiskIdle || gotOn.AttachedInstanceID != nil || gotOn.BootFailures != 0 || !gotOn.LastUsedAt.Equal(termAt) {
		t.Fatalf("上线实例终止后盘应转 idle、清零 boot_failures、刷新 last_used_at：%+v err=%v", gotOn, err)
	}

	// 毒盘熔断第 1 次：未上线终止 -> boot_failures=1、回 idle、不刷新 last_used_at。
	instTox1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-tox-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed1, err := s.ClaimIdleCacheDiskForInstance(ctx, instTox1.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, 0, termAt)
	if err != nil || claimed1 == nil || claimed1.ID != disk.ID {
		t.Fatalf("认领毒盘失败：%+v err=%v", claimed1, err)
	}
	fail1At := termAt.Add(10 * time.Minute)
	if _, err := s.FinalizeTerminatedInstance(ctx, instTox1.ID, "boot_timeout", fail1At); err != nil {
		t.Fatal(err)
	}
	after1, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil || after1.State != CacheDiskIdle || after1.BootFailures != 1 || !after1.LastUsedAt.Equal(termAt) {
		t.Fatalf("第 1 次未上线终止应 boot_failures=1、回 idle 且不刷新 last_used_at：%+v err=%v", after1, err)
	}

	// 毒盘熔断第 2 次：boot_failures=2 达到阈值 -> 直接转 deleting 且不刷新 last_used_at。
	instTox2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-tox-2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed2, err := s.ClaimIdleCacheDiskForInstance(ctx, instTox2.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, 0, fail1At)
	if err != nil || claimed2 == nil || claimed2.ID != disk.ID {
		t.Fatalf("第 2 次认领毒盘失败：%+v err=%v", claimed2, err)
	}
	fail2At := termAt.Add(20 * time.Minute)
	if _, err := s.FinalizeTerminatedInstance(ctx, instTox2.ID, "boot_timeout", fail2At); err != nil {
		t.Fatal(err)
	}
	after2, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil || after2.State != CacheDiskDeleting || after2.BootFailures != ToxicCacheDiskBootFailureThreshold || !after2.LastUsedAt.Equal(termAt) || !strings.Contains(after2.LastError, "毒盘熔断") {
		t.Fatalf("第 2 次未上线终止应触发毒盘熔断直接转 deleting 且不刷新 last_used_at：%+v err=%v", after2, err)
	}
}

func TestStoreFinalizeTerminatedInstanceIncompatibleDisk(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-fin-incomp", 100)
	termAt := time.Now().UTC().Truncate(time.Microsecond)

	// 调用方传入 diskCompatible=false 时，即使上线也直接转 deleting。
	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-incomp-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	d1, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst1.ID, Name: "kiln-cache-incomp-1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, d1.ID, "us-central1-a", "ref-incomp-1"); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, inst1.ID, "fin-incomp-1")
	if _, err := s.FinalizeTerminatedInstanceWithDiskPolicy(ctx, inst1.ID, "idle_timeout", termAt, false); err != nil {
		t.Fatal(err)
	}
	got1, err := s.GetCacheDisk(ctx, d1.ID)
	if err != nil || got1.State != CacheDiskDeleting || got1.BootFailures != 0 || !got1.LastUsedAt.Equal(termAt) {
		t.Fatalf("diskCompatible=false 时应直接转 deleting：%+v err=%v", got1, err)
	}

	// 模板容量变更时，默认 FinalizeTerminatedInstance 亦直接转 deleting。
	inst2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "fin-incomp-2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst2.ID, Name: "kiln-cache-incomp-2", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, d2.ID, "us-central1-a", "ref-incomp-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: p.ID, Name: tpl.Name, Platforms: tpl.Platforms, Executors: tpl.Executors,
		CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes, MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		CacheDiskEnabled: true, CacheDiskSizeGB: 200,
	}, false); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, inst2.ID, "fin-incomp-2")
	if _, err := s.FinalizeTerminatedInstance(ctx, inst2.ID, "idle_timeout", termAt); err != nil {
		t.Fatal(err)
	}
	got2, err := s.GetCacheDisk(ctx, d2.ID)
	if err != nil || got2.State != CacheDiskDeleting {
		t.Fatalf("模板规格变更后终止实例应将旧规格盘直接转 deleting：%+v err=%v", got2, err)
	}
}

func TestStoreFinalizeBackfillsLastRepoIDAndPreservesWhenIdle(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-repo-backfill", 100)
	if _, err := db.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES (501, 1, 1, 'org', 'r501', 'https://example.com/501.git'),
		       (502, 1, 1, 'org', 'r502', 'https://example.com/502.git')`); err != nil {
		t.Fatal(err)
	}

	// 实例 1 执行过 501 和 502（502 更新），释放盘回 idle 时应回填 last_repo_id = 502。
	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-bf-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst1.ID,
		Name: "kiln-cache-bf-1", SizeGB: 100, DiskType: "pd-balanced", ArchKey: "linux/amd64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "ref-bf-1"); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, inst1.ID, "inst-bf-1")
	var runner1ID int64
	if err := db.QueryRow(ctx, `SELECT runner_id FROM cloud_instances WHERE id=$1`, inst1.ID).Scan(&runner1ID); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().Truncate(time.Microsecond)
	insertAttempt := func(repoID int64, key string, runnerID int64, finishedAt time.Time) {
		t.Helper()
		var runID, jobID int64
		if err := db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
			VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', $2, 'active') RETURNING id`,
			repoID, "run-"+key).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, $2, $2, $2, '{}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`,
			runID, "job-"+key).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
			VALUES ($1, 1, $2, $3, 'succeeded', $4, $5)`,
			jobID, runnerID, "req-"+key, finishedAt.Add(-time.Minute), finishedAt); err != nil {
			t.Fatal(err)
		}
	}
	insertAttempt(501, "k1", runner1ID, t0.Add(-5*time.Minute))
	insertAttempt(502, "k2", runner1ID, t0.Add(-1*time.Minute))

	if _, err := s.FinalizeTerminatedInstance(ctx, inst1.ID, "idle", t0); err != nil {
		t.Fatal(err)
	}
	got1, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil || got1.State != CacheDiskIdle || got1.LastRepoID == nil || *got1.LastRepoID != 502 {
		t.Fatalf("释放盘回 idle 应回填最近任务仓库 502：%+v err=%v", got1, err)
	}

	// 实例 2 认领该盘上线但未执行任何任务即终止 -> 应保留原 last_repo_id = 502。
	inst2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-bf-2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimIdleCacheDiskForInstance(ctx, inst2.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, 502, t0); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, inst2.ID, "inst-bf-2")
	if _, err := s.FinalizeTerminatedInstance(ctx, inst2.ID, "idle", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got2, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil || got2.State != CacheDiskIdle || got2.LastRepoID == nil || *got2.LastRepoID != 502 {
		t.Fatalf("无任务执行时释放盘应保留原 last_repo_id=502：%+v err=%v", got2, err)
	}
}

func TestStoreCacheDiskPurge(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-purge-disk", 100)

	cutoff := time.Now().UTC().Add(-12 * time.Hour).Truncate(time.Microsecond)
	oldTime := cutoff.Add(-time.Hour)
	newTime := cutoff.Add(time.Hour)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-purge-att", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	insertDisk := func(name string, state CacheDiskState, instID *int64, lastUsed time.Time, deletedAt *time.Time, billed bool) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
			provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state,
			attached_instance_id, last_used_at, deleted_at, billed_reported
		) VALUES ($1,$2,$3,'us-central1-a',$4,100,'pd-balanced',$5,$6,$7,$8,$9) RETURNING id`,
			p.ID, tpl.ID, name, "ref-"+name, state, instID, lastUsed, deletedAt, billed).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	expiredIdleID := insertDisk("d-idle-old", CacheDiskIdle, nil, oldTime, nil, false)
	freshIdleID := insertDisk("d-idle-new", CacheDiskIdle, nil, newTime, nil, false)
	oldAttachedID := insertDisk("d-att-old", CacheDiskAttached, &inst.ID, oldTime, nil, false)
	deletingID := insertDisk("d-deleting", CacheDiskDeleting, nil, oldTime, nil, false)
	oldDeletedBilledID := insertDisk("d-deleted-old-billed", CacheDiskDeleted, nil, oldTime, &oldTime, true)
	oldDeletedUnbilledID := insertDisk("d-deleted-old-unbilled", CacheDiskDeleted, nil, oldTime, &oldTime, false)
	oldFailedBilledID := insertDisk("d-failed-old-billed", CacheDiskFailed, nil, oldTime, &oldTime, true)
	newDeletedID := insertDisk("d-deleted-new", CacheDiskDeleted, nil, newTime, &newTime, true)

	// MarkCacheDiskFailed 对从未建出云端盘（provider_ref=''）的失败盘自动标 billed_reported=true，防止滞留。
	instFail, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-purge-fail", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	neverCreatedDisk, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: instFail.ID,
		Name: "d-failed-never-created", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkCacheDiskFailed(ctx, neverCreatedDisk.ID, "create failed", oldTime); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetCacheDisk(ctx, neverCreatedDisk.ID); err != nil || !got.BilledReported {
		t.Fatalf("从未建出的失败缓存盘应标记 billed_reported=true：%+v err=%v", got, err)
	}

	counts, err := s.Purge(ctx, cutoff)
	if err != nil {
		t.Fatalf("Purge 失败：%v", err)
	}
	if counts["cloud_cache_disks_expired"] != 1 || counts["cloud_cache_disks"] != 3 {
		t.Fatalf("Purge 缓存盘计数不符：%+v", counts)
	}

	gotExp, err := s.GetCacheDisk(ctx, expiredIdleID)
	if err != nil || gotExp.State != CacheDiskDeleting || gotExp.LastError != expiredCacheDiskReason {
		t.Fatalf("超期 idle 盘应标记 deleting 并写入原因：%+v err=%v", gotExp, err)
	}
	if gotFresh, err := s.GetCacheDisk(ctx, freshIdleID); err != nil || gotFresh.State != CacheDiskIdle {
		t.Fatalf("未超期 idle 盘应保持 idle：%+v err=%v", gotFresh, err)
	}
	if gotAtt, err := s.GetCacheDisk(ctx, oldAttachedID); err != nil || gotAtt.State != CacheDiskAttached {
		t.Fatalf("挂载中盘即使 last_used_at 早于 cutoff 也不应过期：%+v err=%v", gotAtt, err)
	}
	if gotDel, err := s.GetCacheDisk(ctx, deletingID); err != nil || gotDel.State != CacheDiskDeleting {
		t.Fatalf("deleting 盘应保留：%+v err=%v", gotDel, err)
	}
	for _, goneID := range []int64{oldDeletedBilledID, oldFailedBilledID, neverCreatedDisk.ID} {
		if _, err := s.GetCacheDisk(ctx, goneID); !errors.Is(err, ErrNotFound) {
			t.Errorf("已结算超期终态盘 %d 应物理删除，实际 err=%v", goneID, err)
		}
	}
	if gotUnbilled, err := s.GetCacheDisk(ctx, oldDeletedUnbilledID); err != nil || gotUnbilled.BilledReported {
		t.Fatalf("未结算终态盘应受保留守卫保护不被 Purge 删除：%+v err=%v", gotUnbilled, err)
	}
	if _, err := s.GetCacheDisk(ctx, newDeletedID); err != nil {
		t.Fatalf("未超期终态盘应保留：err=%v", err)
	}
}

func TestStoreCacheDiskCrossProviderIsolationAndUpdateTemplateGuarded(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p1, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-xprov", 100)
	p2, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-tpl-xprov-2", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds2"),
	})
	if err != nil {
		t.Fatal(err)
	}

	tplInput := func(provID int64) TemplateInput {
		return TemplateInput{
			ProviderID: provID, Name: tpl.Name, Platforms: tpl.Platforms, Executors: tpl.Executors,
			CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes, MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
			CacheDiskEnabled: true, CacheDiskSizeGB: 100,
		}
	}

	if _, err := s.UpdateTemplateGuarded(ctx, 99999999, tplInput(p2.ID), true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateTemplateGuarded 不存在模板应返回 ErrNotFound，实际 %v", err)
	}

	// 1. 存在活跃实例时 UpdateTemplateGuarded(forbidActive=true) 返回 ActiveInstancesError；forbidActive=false 放行。
	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p1.ID, TemplateID: tpl.ID, Name: "inst-xprov-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, tplInput(p2.ID), true); !errors.Is(err, ErrActiveInstances) {
		t.Fatalf("存在活跃实例时 UpdateTemplateGuarded(forbidActive=true) 应返回 ErrActiveInstances，实际 %v", err)
	}
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, tplInput(p1.ID), false); err != nil {
		t.Fatalf("forbidActive=false 应放行，实际 %v", err)
	}

	// 挂一块属于 P1 的盘，模拟模板随后切到 P2（例如历史残留），验证 FinalizeTerminatedInstance 识别 provider_id 不一致直接转 deleting。
	diskAttached, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p1.ID, TemplateID: tpl.ID, InstanceID: inst1.ID,
		Name: "kiln-cache-xprov-att", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, diskAttached.ID, "us-central1-a", "projects/p1/zones/us-central1-a/disks/kiln-cache-xprov-att"); err != nil {
		t.Fatal(err)
	}
	attachTestRunnerToInstance(t, db, inst1.ID, "inst-xprov-1")
	if _, err := db.Exec(ctx, `UPDATE cloud_templates SET provider_id=$2 WHERE id=$1`, tpl.ID, p2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst1.ID, "idle_timeout", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	gotAtt, err := s.GetCacheDisk(ctx, diskAttached.ID)
	if err != nil || gotAtt.State != CacheDiskDeleting {
		t.Fatalf("模板切换云账号后旧账号 attached 盘终止应直接转 deleting：%+v err=%v", gotAtt, err)
	}
	if err := s.MarkCacheDiskDeleted(ctx, diskAttached.ID, "cleaned", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// 2. ClaimIdleCacheDiskForInstance 绝不认领不同 provider_id 的 idle 盘，只认领同账号盘。
	var p1IdleID int64
	if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state
	) VALUES ($1,$2,'kiln-cache-xprov-p1-idle','us-central1-a','projects/p1/zones/us-central1-a/disks/p1-idle',100,'pd-balanced','linux/amd64','idle') RETURNING id`,
		p1.ID, tpl.ID).Scan(&p1IdleID); err != nil {
		t.Fatal(err)
	}
	instP2, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p2.ID, TemplateID: tpl.ID, Name: "inst-xprov-p2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedCross, err := s.ClaimIdleCacheDiskForInstance(ctx, instP2.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, 0, time.Now().UTC())
	if err != nil || claimedCross != nil {
		t.Fatalf("P2 实例绝不能认领 P1 的空闲盘：claimed=%+v err=%v", claimedCross, err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, instP2.ID, "manual", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// 3. 存在非终态盘（p1IdleID）时 UpdateTemplateGuarded(forbidActive=true) 返回 ActiveCacheDisksError；清理为终态后放行并成功切换 provider_id。
	_, err = s.UpdateTemplateGuarded(ctx, tpl.ID, tplInput(p1.ID), true)
	if diskErr, ok := errors.AsType[*ActiveCacheDisksError](err); !ok || !errors.Is(err, ErrActiveCacheDisks) || diskErr.Count != 1 {
		t.Fatalf("存在非终态盘时 UpdateTemplateGuarded(forbidActive=true) 应返回 ActiveCacheDisksError(1)，实际 %v", err)
	}
	if err := s.MarkCacheDiskDeleted(ctx, p1IdleID, "cleaned", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdateTemplateGuarded(ctx, tpl.ID, tplInput(p1.ID), true)
	if err != nil || updated.ProviderID != p1.ID {
		t.Fatalf("仅剩终态资源时 UpdateTemplateGuarded 应放行并更新 provider_id：tpl=%+v err=%v", updated, err)
	}
}

func TestStoreDeleteGuardsUnbilledAndPriority(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-unbilled-prio", 60)

	// 1. 同时存在活跃实例与未结算终态实例：优先返回 ActiveInstancesError。
	instDone, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-unbilled-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceFailedAt(ctx, instDone.ID, "create_failed", "boom", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	instAct, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-active-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if aerr, ok := errors.AsType[*ActiveInstancesError](s.DeleteTemplateGuarded(ctx, tpl.ID)); !ok || aerr.Count != 1 {
		t.Fatalf("活跃实例应优先于未结算实例拦截删模板，实际 %v", aerr)
	}
	if aerr, ok := errors.AsType[*ActiveInstancesError](s.DeleteProviderGuarded(ctx, p.ID)); !ok || aerr.Count != 1 {
		t.Fatalf("活跃实例应优先于未结算实例拦截删账号，实际 %v", aerr)
	}

	// 2. 终止活跃实例（变为第 2 条未结算终态实例）+ 种一块 idle 缓存盘：优先返回 ActiveCacheDisksError。
	if _, err := s.FinalizeTerminatedInstance(ctx, instAct.ID, "manual", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var diskID int64
	if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-unbilled-prio','us-central1-a','ref-up',60,'pd-balanced','idle') RETURNING id`,
		p.ID, tpl.ID).Scan(&diskID); err != nil {
		t.Fatal(err)
	}
	if derr, ok := errors.AsType[*ActiveCacheDisksError](s.DeleteTemplateGuarded(ctx, tpl.ID)); !ok || derr.Count != 1 {
		t.Fatalf("非终态盘应优先于未结算实例拦截删模板，实际 %v", derr)
	}
	if derr, ok := errors.AsType[*ActiveCacheDisksError](s.DeleteProviderGuarded(ctx, p.ID)); !ok || derr.Count != 1 {
		t.Fatalf("非终态盘应优先于未结算实例拦截删账号，实际 %v", derr)
	}

	// 3. 删除缓存盘后仅剩 2 条未结算终态实例：Delete* 拦截 UnbilledInstancesError(2)，Update*Guarded 仍放行。
	if err := s.MarkCacheDiskDeleted(ctx, diskID, "cleaned", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if uerr, ok := errors.AsType[*UnbilledInstancesError](s.DeleteTemplateGuarded(ctx, tpl.ID)); !ok || !errors.Is(uerr, ErrUnbilledInstances) || uerr.Count != 2 {
		t.Fatalf("未结算实例应拦截删模板并返回 Count=2，实际 %v", uerr)
	}
	if uerr, ok := errors.AsType[*UnbilledInstancesError](s.DeleteProviderGuarded(ctx, p.ID)); !ok || !errors.Is(uerr, ErrUnbilledInstances) || uerr.Count != 2 {
		t.Fatalf("未结算实例应拦截删账号并返回 Count=2，实际 %v", uerr)
	}
	if _, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"updated-while-unbilled"}`),
	}, true); err != nil {
		t.Fatalf("存在未结算终态实例时 UpdateProviderGuarded(forbidActive=true) 应放行，实际 %v", err)
	}

	// 4. 全部结算后放行删除。
	for _, id := range []int64{instDone.ID, instAct.ID} {
		if _, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
			InstanceID: id, Month: time.Now().UTC().Format("2006-01"),
			ProviderKind: p.Kind, ProviderName: p.Name, TemplateName: tpl.Name,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteTemplateGuarded(ctx, tpl.ID); err != nil {
		t.Fatalf("结算后删除模板应成功，实际 %v", err)
	}
	if err := s.DeleteProviderGuarded(ctx, p.ID); err != nil {
		t.Fatalf("结算后删除云账号应成功，实际 %v", err)
	}
}
