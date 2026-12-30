package autoscale

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustCreateCacheDiskTemplate(t *testing.T, s *Store, name string, sizeGB int) (*CloudProvider, *CloudTemplate) {
	t.Helper()
	ctx := t.Context()
	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-" + name, Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: name, Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 2, Spot: true, HourlyCostUSD: 0.36, MaxInstances: 5,
		CacheDiskEnabled: true, CacheDiskSizeGB: sizeGB,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, tpl
}

func assertInstDisk(t *testing.T, label string, inst *CloudInstance, err error, wantDiskID int64, wantDiskName string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s 失败：%v", label, err)
	}
	if inst.CacheDiskID == nil || *inst.CacheDiskID != wantDiskID || inst.CacheDiskName != wantDiskName {
		t.Fatalf("%s LEFT JOIN 异常：%+v", label, inst)
	}
}

func TestStoreCacheDiskStateAndInstanceJoin(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	for _, st := range []CacheDiskState{CacheDiskCreating, CacheDiskAttached, CacheDiskIdle, CacheDiskDeleting} {
		if !st.Active() || st.Terminal() {
			t.Errorf("状态 %s 应为 Active 且非 Terminal", st)
		}
	}
	for _, st := range []CacheDiskState{CacheDiskDeleted, CacheDiskFailed} {
		if st.Active() || !st.Terminal() {
			t.Errorf("状态 %s 应为 Terminal 且非 Active", st)
		}
	}

	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-join", 100)
	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-cd-join-1", RequestID: "req-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.UpdateInstanceRequestID(ctx, inst1.ID, "req-2"); err != nil {
		t.Fatalf("creating 状态更新 request_id 失败：%v", err)
	}
	if err := s.UpdateInstanceRequestID(ctx, 99999999, "req-x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的实例应返回 ErrNotFound，实际 %v", err)
	}

	disk1, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst1.ID,
		Name: "kiln-cache-join-1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if disk1.State != CacheDiskCreating || disk1.AttachedInstanceID == nil || *disk1.AttachedInstanceID != inst1.ID {
		t.Fatalf("CreateCacheDiskForInstance 结果异常：%+v", disk1)
	}

	gotInst, err := s.GetInstance(ctx, inst1.ID)
	assertInstDisk(t, "GetInstance", gotInst, err, disk1.ID, disk1.Name)
	if gotInst.RequestID != "req-2" {
		t.Fatalf("RequestID = %q，期望 req-2", gotInst.RequestID)
	}
	gotByName, err := s.GetInstanceByName(ctx, inst1.Name)
	assertInstDisk(t, "GetInstanceByName", gotByName, err, disk1.ID, disk1.Name)

	activeInsts, err := s.ListActiveInstances(ctx)
	if err != nil || len(activeInsts) != 1 {
		t.Fatalf("ListActiveInstances 异常：len=%d err=%v", len(activeInsts), err)
	}
	assertInstDisk(t, "ListActiveInstances", &activeInsts[0], nil, disk1.ID, disk1.Name)

	recentInsts, err := s.ListRecentInstances(ctx, 10)
	if err != nil || len(recentInsts) != 1 {
		t.Fatalf("ListRecentInstances 异常：len=%d err=%v", len(recentInsts), err)
	}
	assertInstDisk(t, "ListRecentInstances", &recentInsts[0], nil, disk1.ID, disk1.Name)

	if gotDisk, err := s.GetCacheDiskByInstance(ctx, inst1.ID); err != nil || gotDisk.ID != disk1.ID {
		t.Fatalf("GetCacheDiskByInstance 异常：%+v err=%v", gotDisk, err)
	}
	if gotDisk, err := s.GetCacheDiskByName(ctx, disk1.Name); err != nil || gotDisk.ID != disk1.ID {
		t.Fatalf("GetCacheDiskByName 异常：%+v err=%v", gotDisk, err)
	}

	if err := s.MarkInstanceBooting(ctx, inst1.ID, "us-central1-a", "inst-ref-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateInstanceRequestID(ctx, inst1.ID, "req-3"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("booting 状态更新 request_id 应返回 ErrInvalidTransition，实际 %v", err)
	}
}

func TestStoreCacheDiskConfirmAndRelease(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-confirm", 100)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-cd-confirm", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-confirm-1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "", "ref"); err == nil {
		t.Fatal("空 zone 应拒绝")
	}
	const ref1 = "projects/p/zones/us-central1-a/disks/kiln-cache-confirm-1"
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", ref1); err != nil {
		t.Fatalf("ConfirmCacheDiskAttached 失败：%v", err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", ref1); err != nil {
		t.Fatalf("ConfirmCacheDiskAttached 同 ref 应幂等：%v", err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-b", ref1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("ConfirmCacheDiskAttached 异区应返回 ErrInvalidTransition，实际 %v", err)
	}
	if err := s.MarkCacheDiskDeleting(ctx, disk.ID, "manual"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("attached 盘不允许 MarkCacheDiskDeleting，实际 %v", err)
	}
	if err := s.MarkCacheDiskDeleted(ctx, disk.ID, "gone", time.Now()); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("attached 盘不允许直接 MarkCacheDiskDeleted，实际 %v", err)
	}

	oldUsed := time.Now().UTC().Add(-4 * time.Hour).Truncate(time.Microsecond)
	if _, err := db.Exec(ctx, `UPDATE cloud_cache_disks SET last_used_at=$2 WHERE id=$1`, disk.ID, oldUsed); err != nil {
		t.Fatal(err)
	}
	coolUntil := time.Now().UTC().Add(15 * time.Second).Truncate(time.Microsecond)
	if err := s.ReleaseCacheDiskToIdle(ctx, disk.ID, &coolUntil, "RESOURCE_IN_USE"); err != nil {
		t.Fatalf("ReleaseCacheDiskToIdle 失败：%v", err)
	}
	after, err := s.GetCacheDisk(ctx, disk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != CacheDiskIdle || after.AttachedInstanceID != nil || !after.LastUsedAt.Equal(oldUsed) || after.CooldownUntil == nil || !after.CooldownUntil.Equal(coolUntil) || after.LastError != "RESOURCE_IN_USE" {
		t.Fatalf("ReleaseCacheDiskToIdle 后字段异常：%+v", after)
	}
	if _, err := s.GetCacheDiskByInstance(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("解绑后 GetCacheDiskByInstance 应返回 ErrNotFound，实际 %v", err)
	}
	if err := s.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, ""); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("idle 盘重复 ReleaseCacheDiskToIdle 应返回 ErrInvalidTransition，实际 %v", err)
	}
}

func TestStoreCacheDiskMissingAndDetachForDeleting(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-detach", 100)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-cd-detach", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	disk1, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-dt-1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk1.ID, "us-central1-a", "ref-dt-1"); err != nil {
		t.Fatal(err)
	}
	missingAt := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.MarkAttachedCacheDiskMissingDeleted(ctx, disk1.ID, "云端磁盘已被手工删除(404)", missingAt); err != nil {
		t.Fatalf("MarkAttachedCacheDiskMissingDeleted 失败：%v", err)
	}
	d1, err := s.GetCacheDisk(ctx, disk1.ID)
	if err != nil || d1.State != CacheDiskDeleted || d1.AttachedInstanceID != nil || d1.DeletedAt == nil || !d1.DeletedAt.Equal(missingAt) {
		t.Fatalf("404 标记 deleted 后状态异常：%+v err=%v", d1, err)
	}

	// 404 原子解绑后同实例可立即建新盘，并验证 creating -> deleting 补全 zone/ref 与 deleting 幂等。
	disk2, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-dt-2", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatalf("404 解绑后同实例建新盘意图失败：%v", err)
	}
	if err := s.DetachCacheDiskForDeleting(ctx, disk2.ID, "us-central1-a", "ref-orphan-2", "建机异常残留云盘"); err != nil {
		t.Fatalf("DetachCacheDiskForDeleting 失败：%v", err)
	}
	if err := s.MarkCacheDiskDeleting(ctx, disk2.ID, "二次标记"); err != nil {
		t.Fatalf("deleting 状态调用 MarkCacheDiskDeleting 应幂等：%v", err)
	}
	deletingList, err := s.ListDeletingCacheDisks(ctx)
	if err != nil || len(deletingList) != 1 || deletingList[0].ID != disk2.ID || deletingList[0].Zone != "us-central1-a" || deletingList[0].ProviderRef != "ref-orphan-2" {
		t.Fatalf("ListDeletingCacheDisks 异常：%+v err=%v", deletingList, err)
	}
	if err := s.MarkCacheDiskDeleted(ctx, disk2.ID, "已删除", time.Now().UTC()); err != nil {
		t.Fatalf("MarkCacheDiskDeleted 失败：%v", err)
	}
}

func TestStoreCacheDiskFailAndListing(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-list", 100)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-cd-list", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	// attached 盘转 deleting 时保留原有 zone/ref。
	disk1, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-ls-1", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmCacheDiskAttached(ctx, disk1.ID, "us-central1-b", "ref-ls-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DetachCacheDiskForDeleting(ctx, disk1.ID, "", "", "手动清理"); err != nil {
		t.Fatal(err)
	}
	d1, err := s.GetCacheDisk(ctx, disk1.ID)
	if err != nil || d1.State != CacheDiskDeleting || d1.Zone != "us-central1-b" || d1.ProviderRef != "ref-ls-1" {
		t.Fatalf("attached 盘 DetachCacheDiskForDeleting 应保留原 zone/ref：%+v err=%v", d1, err)
	}

	// creating -> failed。
	disk2, err := s.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: p.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
		Name: "kiln-cache-ls-2", SizeGB: 100, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	failedAt := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.MarkCacheDiskFailed(ctx, disk2.ID, "stockout", failedAt); err != nil {
		t.Fatalf("MarkCacheDiskFailed 失败：%v", err)
	}
	d2, err := s.GetCacheDisk(ctx, disk2.ID)
	if err != nil || d2.State != CacheDiskFailed || d2.AttachedInstanceID != nil || d2.DeletedAt == nil || !d2.DeletedAt.Equal(failedAt) {
		t.Fatalf("MarkCacheDiskFailed 后状态异常：%+v err=%v", d2, err)
	}

	nonTerm, err := s.ListNonTerminalCacheDisks(ctx)
	if err != nil || len(nonTerm) != 1 || nonTerm[0].ID != disk1.ID {
		t.Fatalf("ListNonTerminalCacheDisks 应只剩 deleting 盘 %d：%+v err=%v", disk1.ID, nonTerm, err)
	}
	onlyActive, err := s.ListCacheDisks(ctx, false, 10)
	if err != nil || len(onlyActive) != 1 || onlyActive[0].ID != disk1.ID {
		t.Fatalf("includeTerminal=false 应返回 1 块活跃盘：%+v err=%v", onlyActive, err)
	}
	allDisks, err := s.ListCacheDisks(ctx, true, 10)
	if err != nil || len(allDisks) != 2 {
		t.Fatalf("includeTerminal=true 应返回 2 块盘：len=%d err=%v", len(allDisks), err)
	}
}

func TestStoreClaimIdleCacheDiskFilteringOrderingAndConcurrency(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-claim", 100)

	now := time.Now().UTC().Truncate(time.Microsecond)
	insertIdle := func(name, zone, diskType string, sizeGB int, lastUsed time.Time, cool *time.Time) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
			provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state, last_used_at, cooldown_until
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'linux/amd64','idle',$8,$9) RETURNING id`,
			p.ID, tpl.ID, name, zone, "projects/p/zones/"+zone+"/disks/"+name, sizeGB, diskType, lastUsed, cool).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	futureCool := now.Add(30 * time.Second)
	pastCool := now.Add(-1 * time.Second)
	_ = insertIdle("d-cooling", "us-central1-a", "pd-balanced", 100, now.Add(-1*time.Minute), &futureCool)
	_ = insertIdle("d-wrong-size", "us-central1-a", "pd-balanced", 200, now.Add(-1*time.Minute), nil)
	_ = insertIdle("d-wrong-type", "us-central1-a", "pd-ssd", 100, now.Add(-1*time.Minute), nil)
	_ = insertIdle("d-wrong-zone", "europe-west1-b", "pd-balanced", 100, now.Add(-1*time.Minute), nil)
	olderID := insertIdle("d-older", "us-central1-a", "pd-balanced", 100, now.Add(-20*time.Minute), nil)
	newestID := insertIdle("d-newest", "us-central1-b", "pd-balanced", 100, now.Add(-5*time.Minute), &pastCool)

	inst1, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-claim-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := s.ClaimIdleCacheDiskForInstance(ctx, inst1.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", nil, 0, now); err != nil || d != nil {
		t.Fatalf("空候选区应返回 nil, nil，实际 disk=%+v err=%v", d, err)
	}

	claimed1, err := s.ClaimIdleCacheDiskForInstance(ctx, inst1.ID, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a", "us-central1-b"}, 0, now)
	if err != nil || claimed1 == nil || claimed1.ID != newestID {
		t.Fatalf("应认领最新可用盘 %d，实际 disk=%+v err=%v", newestID, claimed1, err)
	}

	const workers = 8
	instIDs := make([]int64, workers)
	for i := range workers {
		inst, _, _, ierr := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: p.ID, TemplateID: tpl.ID, Name: fmt.Sprintf("inst-race-%d", i), Spot: true, TriggerReason: TriggerOverflow,
		})
		if ierr != nil {
			t.Fatal(ierr)
		}
		instIDs[i] = inst.ID
	}

	var won atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for _, iid := range instIDs {
		wg.Go(func() {
			<-start
			d, cerr := s.ClaimIdleCacheDiskForInstance(ctx, iid, tpl.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a", "us-central1-b"}, 0, now)
			if cerr != nil {
				errs <- cerr
				return
			}
			if d != nil {
				if d.ID != olderID {
					errs <- fmt.Errorf("认领到非预期盘 %d，期望 %d", d.ID, olderID)
					return
				}
				won.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for cerr := range errs {
		t.Fatalf("并发认领报错：%v", cerr)
	}
	if won.Load() != 1 {
		t.Fatalf("并发认领同一空闲盘应严格成功 1 次，实际 %d 次", won.Load())
	}
}

func TestStoreSharedCacheDiskPoolRepoAffinityAndIsolation(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-shared-pool", Kind: "gcp", Enabled: true, MaxInstances: 10, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	mkTpl := func(name string, cpu float64, platforms []string, sizeGB int) *CloudTemplate {
		t.Helper()
		tpl, err := s.CreateTemplate(ctx, TemplateInput{
			ProviderID: p.ID, Name: name, Platforms: platforms, Executors: []string{"oci", "host"},
			CPU: cpu, MemoryBytes: int64(cpu) * 2 << 30, MaxJobs: 1, Spot: true, MaxInstances: 4,
			CacheDiskEnabled: true, CacheDiskSizeGB: sizeGB,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tpl
	}
	tpl2C := mkTpl("linux-2c", 2, []string{"linux/amd64"}, 100)
	tpl4C := mkTpl("linux-4c", 4, []string{"linux/amd64"}, 100)
	tpl8C := mkTpl("linux-8c", 8, []string{"linux/amd64"}, 100)
	tplArm := mkTpl("linux-arm-4c", 4, []string{"linux/arm64"}, 100)
	tplBig := mkTpl("linux-big-4c", 4, []string{"linux/amd64"}, 200)
	tplNoArch := mkTpl("legacy-no-arch", 4, nil, 100)

	now := time.Now().UTC().Truncate(time.Microsecond)
	insertDisk := func(tplID int64, name, archKey, diskType string, sizeGB int, lastRepoID *int64, lastUsed time.Time) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
			provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, last_repo_id, state, last_used_at
		) VALUES ($1,$2,$3,'us-central1-a',$4,$5,$6,$7,$8,'idle',$9) RETURNING id`,
			p.ID, tplID, name, "ref-"+name, sizeGB, diskType, archKey, lastRepoID, lastUsed).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	repoA := int64(101)
	repoB := int64(202)
	// 2C 模板创建的盘（repoA，较老）与 4C 模板创建的盘（repoB，较新），同属 linux/amd64 + pd-balanced + 100GB 共享池。
	diskRepoA := insertDisk(tpl2C.ID, "d-2c-repo-a", "linux/amd64", "pd-balanced", 100, &repoA, now.Add(-30*time.Minute))
	diskRepoB := insertDisk(tpl4C.ID, "d-4c-repo-b", "linux/amd64", "pd-balanced", 100, &repoB, now.Add(-5*time.Minute))
	// 隔离样本：不同架构、不同盘型、不同容量、以及无 arch_key 的遗留盘。
	diskArm := insertDisk(tplArm.ID, "d-arm-repo-a", "linux/arm64", "pd-balanced", 100, &repoA, now.Add(-1*time.Minute))
	_ = insertDisk(tpl4C.ID, "d-ssd-repo-a", "linux/amd64", "pd-ssd", 100, &repoA, now.Add(-1*time.Minute))
	_ = insertDisk(tplBig.ID, "d-200g-repo-a", "linux/amd64", "pd-balanced", 200, &repoA, now.Add(-1*time.Minute))
	diskLegacy := insertDisk(tplNoArch.ID, "d-legacy-noarch", "", "pd-balanced", 100, &repoA, now.Add(-1*time.Minute))

	// 1. 8C 模板扩容 repoA：跨套餐共享认领 2C 创建的 repoA 盘（即使 4C 的 repoB 盘更新）。
	inst8CA, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl8C.ID, Name: "inst-8c-a", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedA, err := s.ClaimIdleCacheDiskForInstance(ctx, inst8CA.ID, tpl8C.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, repoA, now)
	if err != nil || claimedA == nil || claimedA.ID != diskRepoA {
		t.Fatalf("8C 实例应优先跨套餐认领同仓库盘 %d，实际=%+v err=%v", diskRepoA, claimedA, err)
	}
	if claimedA.ArchKey != "linux/amd64" || claimedA.LastRepoID == nil || *claimedA.LastRepoID != repoA {
		t.Fatalf("认领盘 ArchKey/LastRepoID 不符：%+v", claimedA)
	}

	// 2. 8C 模板扩容陌生仓库 repoC(303)：无匹配仓库时按 last_used_at DESC 认领剩余同池盘 diskRepoB，绝不越池拿 arm/ssd/200g/legacy。
	inst8CC, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl8C.ID, Name: "inst-8c-c", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedB, err := s.ClaimIdleCacheDiskForInstance(ctx, inst8CC.ID, tpl8C.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, 303, now)
	if err != nil || claimedB == nil || claimedB.ID != diskRepoB {
		t.Fatalf("无同仓库盘时应按最近使用认领同池盘 %d，实际=%+v err=%v", diskRepoB, claimedB, err)
	}

	// 3. 同池空闲盘耗尽后，再次以 linux/amd64 认领返回 nil（证明不同架构/盘型/容量严格隔离）。
	inst8CEmpty, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl8C.ID, Name: "inst-8c-empty", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := s.ClaimIdleCacheDiskForInstance(ctx, inst8CEmpty.ID, tpl8C.ID, "linux/amd64", 100, "pd-balanced", []string{"us-central1-a"}, repoA, now); err != nil || d != nil {
		t.Fatalf("同池耗尽后绝不可越池认领其他架构/盘型/容量盘：disk=%+v err=%v", d, err)
	}

	// 4. arm64 模板只能认领 arm64 盘；archKey=="" 时回退按 template_id 认领 legacy 盘。
	instArm, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tplArm.ID, Name: "inst-arm", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := s.ClaimIdleCacheDiskForInstance(ctx, instArm.ID, tplArm.ID, "linux/arm64", 100, "pd-balanced", []string{"us-central1-a"}, repoA, now); err != nil || d == nil || d.ID != diskArm {
		t.Fatalf("arm64 模板应认领 arm64 盘 %d：disk=%+v err=%v", diskArm, d, err)
	}
	instLeg, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tplNoArch.ID, Name: "inst-legacy", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := s.ClaimIdleCacheDiskForInstance(ctx, instLeg.ID, tplNoArch.ID, "", 100, "pd-balanced", []string{"us-central1-a"}, repoA, now); err != nil || d == nil || d.ID != diskLegacy {
		t.Fatalf("archKey 为空时应兼容回退按 template_id 认领 %d：disk=%+v err=%v", diskLegacy, d, err)
	}
}

func TestStoreCacheDiskGuards(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateCacheDiskTemplate(t, s, "tpl-guards", 100)

	if err := s.DeleteTemplateGuarded(ctx, 99999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteTemplateGuarded 不存在应返回 ErrNotFound，实际 %v", err)
	}
	if err := s.DeleteProviderGuarded(ctx, 99999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteProviderGuarded 不存在应返回 ErrNotFound，实际 %v", err)
	}

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-guard-1", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTemplateGuarded(ctx, tpl.ID); !errors.Is(err, ErrActiveInstances) {
		t.Fatalf("存在活跃实例时 DeleteTemplateGuarded 应返回 ErrActiveInstances，实际 %v", err)
	}
	if err := s.DeleteProviderGuarded(ctx, p.ID); !errors.Is(err, ErrActiveInstances) {
		t.Fatalf("存在活跃实例时 DeleteProviderGuarded 应返回 ErrActiveInstances，实际 %v", err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst.ID, "manual", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	var idleDiskID int64
	if err := db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-guard-idle','us-central1-a','ref-guard',100,'pd-balanced','idle') RETURNING id`,
		p.ID, tpl.ID).Scan(&idleDiskID); err != nil {
		t.Fatal(err)
	}

	_, err = s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"changed"}`),
	}, true)
	if diskErr, ok := errors.AsType[*ActiveCacheDisksError](err); !ok || !errors.Is(err, ErrActiveCacheDisks) || diskErr.Count != 1 {
		t.Fatalf("存在非终态缓存盘时 UpdateProviderGuarded(forbidActive=true) 应返回 ActiveCacheDisksError(1)，实际 %v", err)
	}
	if _, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 7,
	}, false); err != nil {
		t.Fatalf("forbidActive=false 应放行，实际 %v", err)
	}

	if diskErr, ok := errors.AsType[*ActiveCacheDisksError](s.DeleteTemplateGuarded(ctx, tpl.ID)); !ok || diskErr.Count != 1 {
		t.Fatalf("存在非终态缓存盘时 DeleteTemplateGuarded 应返回 ActiveCacheDisksError(1)，实际 %v", diskErr)
	}
	if diskErr, ok := errors.AsType[*ActiveCacheDisksError](s.DeleteProviderGuarded(ctx, p.ID)); !ok || diskErr.Count != 1 {
		t.Fatalf("存在非终态缓存盘时 DeleteProviderGuarded 应返回 ActiveCacheDisksError(1)，实际 %v", diskErr)
	}

	if err := s.MarkCacheDiskDeleted(ctx, idleDiskID, "manual", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, size_gb, state, deleted_at
	) VALUES ($1,$2,'kiln-cache-guard-failed',100,'failed',now())`, p.ID, tpl.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"changed"}`),
	}, true); err != nil {
		t.Fatalf("仅剩终态盘时 UpdateProviderGuarded 应放行（即使存在未结算终态实例），实际 %v", err)
	}
	if uerr, ok := errors.AsType[*UnbilledInstancesError](s.DeleteTemplateGuarded(ctx, tpl.ID)); !ok || !errors.Is(uerr, ErrUnbilledInstances) || uerr.Count != 1 {
		t.Fatalf("存在未结算终态实例时 DeleteTemplateGuarded 应返回 UnbilledInstancesError(1)，实际 %v", uerr)
	}
	if uerr, ok := errors.AsType[*UnbilledInstancesError](s.DeleteProviderGuarded(ctx, p.ID)); !ok || !errors.Is(uerr, ErrUnbilledInstances) || uerr.Count != 1 {
		t.Fatalf("存在未结算终态实例时 DeleteProviderGuarded 应返回 UnbilledInstancesError(1)，实际 %v", uerr)
	}
	if _, err := s.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID: inst.ID, Month: time.Now().UTC().Format("2006-01"),
		ProviderKind: p.Kind, ProviderName: p.Name, TemplateName: tpl.Name, RuntimeSeconds: 60,
	}); err != nil {
		t.Fatalf("结算终态实例失败：%v", err)
	}
	if err := s.DeleteTemplateGuarded(ctx, tpl.ID); err != nil {
		t.Fatalf("仅剩已结算终态实例与终态盘时 DeleteTemplateGuarded 应成功，实际 %v", err)
	}
	if _, err := s.GetTemplate(ctx, tpl.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除模板后应返回 ErrNotFound，实际 %v", err)
	}
	if err := s.DeleteProviderGuarded(ctx, p.ID); err != nil {
		t.Fatalf("无活跃资源时 DeleteProviderGuarded 应成功，实际 %v", err)
	}
	if _, err := s.GetProvider(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除云账号后应返回 ErrNotFound，实际 %v", err)
	}
}

func TestStoreListCacheDisksByTemplateAndCheckNoActiveProviderResources(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tpl1 := mustCreateCacheDiskTemplate(t, s, "tpl-list-1", 60)
	tpl2, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "tpl-list-2", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true, MaxInstances: 2,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.CheckNoActiveProviderResources(ctx, p.ID); err != nil {
		t.Fatalf("无活跃资源时 CheckNoActiveProviderResources 应返回 nil，实际 %v", err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES
		($1,$2,'disk-t1-idle','us-central1-a','ref-1',60,'pd-balanced','idle'),
		($1,$3,'disk-t2-idle','us-central1-a','ref-2',60,'pd-balanced','idle')`,
		p.ID, tpl1.ID, tpl2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, deleted_at
	) VALUES ($1,$2,'disk-t1-del','us-central1-a','ref-3',60,'pd-balanced','deleted',now())`,
		p.ID, tpl1.ID); err != nil {
		t.Fatal(err)
	}

	if derr, ok := errors.AsType[*ActiveCacheDisksError](s.CheckNoActiveProviderResources(ctx, p.ID)); !ok || derr.Count != 2 {
		t.Fatalf("存在 2 块非终态盘时 CheckNoActiveProviderResources 应返回 Count=2，实际 %v", derr)
	}
	activeT1, err := s.ListCacheDisksByTemplate(ctx, tpl1.ID, false, 10)
	if err != nil || len(activeT1) != 1 || activeT1[0].Name != "disk-t1-idle" {
		t.Fatalf("ListCacheDisksByTemplate(includeTerminal=false) 异常：%+v err=%v", activeT1, err)
	}
	allT1, err := s.ListCacheDisksByTemplate(ctx, tpl1.ID, true, 10)
	if err != nil || len(allT1) != 2 {
		t.Fatalf("ListCacheDisksByTemplate(includeTerminal=true) 异常：%+v err=%v", allT1, err)
	}
}
