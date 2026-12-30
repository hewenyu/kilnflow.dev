package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/retention"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestController_CacheDiskAtomicCreateUnbindAndReuse(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-reuse", true, 5)
	// 故意省略 disk_type，验证 GCP 历史配置自动回退为 pd-balanced。
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-cache-reuse", 3, 60, `{"zones":["us-central1-a"]}`)

	// 第 1 次扩容：无空闲盘 -> 原子新建盘并绑定挂载。
	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 {
		t.Fatalf("应创建 1 台实例，实际 %d", len(created))
	}
	spec1 := created[0].Spec
	assertNewCacheDiskSpec(t, spec1.CacheDisk, 60, testGCPDiskType)

	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil || inst1.CacheDiskName != spec1.CacheDisk.Name {
		t.Fatalf("首次扩容实例状态异常：%+v err=%v", inst1, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, disk, inst1.ID, "us-central1-a", testGCPDiskType)

	// Runner 上线完成任务后空闲退役 -> 销毁 VM，盘保留并解绑回 idle。
	sr1 := h.enrollSimulatedRunner(spec1, 4, 8, 1)
	jobs := sr1.acquire()
	if len(jobs) != 1 || jobs[0].JobId != job1 {
		t.Fatalf("应领取 job1=%d，实际 %+v", job1, jobs)
	}
	sr1.completeSuccess(jobs[0].Ref)
	sr1.retire("idle")
	h.Advance(10 * time.Minute)
	mustReconcile(t, h)

	diskAfter1 := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskIdle, 0)
	if diskAfter1.AttachedInstanceID != nil || !diskAfter1.LastUsedAt.Equal(h.Now()) {
		t.Fatalf("上线实例解绑应清空绑定并刷新 last_used_at=%s：%+v", h.Now(), diskAfter1)
	}
	if remoteDisks := h.fake.Disks(); len(remoteDisks) != 1 || len(remoteDisks[0].Users) != 0 {
		t.Fatalf("云端缓存盘应保留且无挂载用户：%+v", remoteDisks)
	}

	// 第 2 次扩容：复用同一块 idle 盘，不新建盘。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 {
		t.Fatalf("应累计创建 2 台实例，实际 %d", len(created))
	}
	spec2 := created[1].Spec
	assertReuseCacheDiskSpec(t, spec2, disk)
	inst2, err := h.store.GetInstanceByName(ctx, spec2.Name)
	if err != nil || inst2.State != InstanceBooting || inst2.CacheDiskID == nil || *inst2.CacheDiskID != disk.ID {
		t.Fatalf("第二次实例应绑定同一缓存盘：%+v err=%v", inst2, err)
	}
	if remoteDisks := h.fake.Disks(); len(remoteDisks) != 1 || len(remoteDisks[0].Users) != 1 {
		t.Fatalf("复用后云端应仍只有 1 块盘且挂在 VM2 上：%+v", remoteDisks)
	}
	allDisks, err := h.store.ListCacheDisks(ctx, true, 10)
	if err != nil || len(allDisks) != 1 || allDisks[0].State != CacheDiskAttached || allDisks[0].TemplateID != tpl.ID {
		t.Fatalf("数据库中应只有 1 块 attached 缓存盘：%+v err=%v", allDisks, err)
	}
}

func assertIdleDiskUnchanged(t *testing.T, h *controllerHarness, diskID int64, wantLastUsed time.Time) {
	t.Helper()
	got, err := h.store.GetCacheDisk(h.t.Context(), diskID)
	if err != nil || got.State != CacheDiskIdle || got.AttachedInstanceID != nil || got.CooldownUntil != nil {
		t.Fatalf("缺货回退后盘应保持 idle 且无冷却：%+v err=%v", got, err)
	}
	if !got.LastUsedAt.Equal(wantLastUsed) {
		t.Fatalf("缺货回退绝不能刷新 last_used_at：want=%s got=%s", wantLastUsed, got.LastUsedAt)
	}
}

func TestController_CacheDiskZoneStockoutFallbackSingleIntentNoFalseFailure(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-zone-fallback", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-multi-zone", 4, 80, `{"disk_type":"hyperdisk-balanced","zones":["us-central1-a","us-central1-b"]}`)

	oldUsed := h.Now().Add(-2 * time.Hour)
	diskA := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-zone-a-11111111", "us-central1-a", 80, "hyperdisk-balanced", oldUsed)

	// A 区 Spot 缺货：放回 idle（不刷 last_used_at），复用同一实例意图行在 B 区原子新建盘成功。
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("跨区回退扩容失败：%v", err)
	}
	assertIdleDiskUnchanged(t, h, diskA.ID, oldUsed)

	recentInsts, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recentInsts) != 1 {
		t.Fatalf("跨区回退应复用同一实例意图行，不应制造假失败行：%+v err=%v", recentInsts, err)
	}
	inst := recentInsts[0]
	if inst.State != InstanceBooting || inst.Zone != "us-central1-b" || inst.CacheDiskID == nil || *inst.CacheDiskID == diskA.ID {
		t.Fatalf("实例应在 B 区启动并挂载新建盘：%+v", inst)
	}
	diskB, err := h.store.GetCacheDisk(ctx, *inst.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, diskB, inst.ID, "us-central1-b", "hyperdisk-balanced")
	if usage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(usage) != 0 {
		t.Fatalf("跨区回退成功不应产生月度 failures：%+v err=%v", usage, err)
	}
	if gotTpl, err := h.store.GetTemplate(ctx, tpl.ID); err != nil || gotTpl.CooldownUntil != nil || gotTpl.LastError != "" {
		t.Fatalf("跨区回退成功不应触发模板冷却：%+v err=%v", gotTpl, err)
	}

	// 全区缺货：两个区均缺货时释放已选盘、实例记 failed、计入 1 次失败并触发模板冷却。
	h.fake.SetStockoutZones("us-central1-a", "us-central1-b")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if usage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(usage) != 1 || usage[0].Failures != 1 {
		t.Fatalf("全区缺货应计入 1 次月度失败：%+v err=%v", usage, err)
	}
	if gotTpl, err := h.store.GetTemplate(ctx, tpl.ID); err != nil || gotTpl.CooldownUntil == nil {
		t.Fatalf("全区缺货后模板应进入冷却期：%+v err=%v", gotTpl, err)
	}
	assertIdleDiskUnchanged(t, h, diskA.ID, oldUsed)
}

func TestController_CacheDiskInUseCooldownAndNotFoundFallback(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-races", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-races", 5, 60, `{"zones":["us-central1-a"]}`)

	// 场景 1：ErrDiskInUse -> 放回 idle + 15s 短冷却、不惩罚模板冷却，换 request_id 无缝建新盘成功。
	oldUsed := h.Now().Add(-time.Hour)
	busyDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-busy-11111111", "us-central1-a", 60, testGCPDiskType, oldUsed)
	h.fake.SetBusyDisks(busyDisk.Name)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ErrDiskInUse 回退扩容失败：%v", err)
	}
	gotBusy, err := h.store.GetCacheDisk(ctx, busyDisk.ID)
	if err != nil || gotBusy.State != CacheDiskIdle || gotBusy.CooldownUntil == nil || !gotBusy.CooldownUntil.Equal(h.Now().Add(diskInUseCooldown)) {
		t.Fatalf("占用盘应放回 idle 并设置 15s 短冷却：%+v err=%v", gotBusy, err)
	}
	if !gotBusy.LastUsedAt.Equal(oldUsed) {
		t.Fatalf("ErrDiskInUse 回退不应刷新 last_used_at：want=%s got=%s", oldUsed, gotBusy.LastUsedAt)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil != nil {
		t.Fatalf("ErrDiskInUse 不应让模板进入冷却期：%+v err=%v", gotTpl, err)
	}
	recent, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recent) != 1 || recent[0].State != InstanceBooting || recent[0].CacheDiskID == nil || *recent[0].CacheDiskID == busyDisk.ID {
		t.Fatalf("应复用唯一实例行并无缝建新盘成功：%+v err=%v", recent, err)
	}

	// 场景 2：云端盘被手工删除（ErrNotFound）-> 原子标 deleted 并无缝建新盘成功。
	goneDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-gone-22222222", "us-central1-a", 60, testGCPDiskType, h.Now())
	h.fake.RemoveDisk(goneDisk.Name)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ErrNotFound 回退扩容失败：%v", err)
	}
	gotGone, err := h.store.GetCacheDisk(ctx, goneDisk.ID)
	if err != nil || gotGone.State != CacheDiskDeleted || gotGone.AttachedInstanceID != nil || gotGone.DeletedAt == nil {
		t.Fatalf("云端 404 的盘应立即标为 deleted 终态：%+v err=%v", gotGone, err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil != nil {
		t.Fatalf("ErrNotFound 回退建新盘成功不应触发模板冷却：%+v", gotTpl)
	}
	if len(h.fake.Created()) != 2 {
		t.Fatalf("两次回退均应成功创建实例，实际 %d", len(h.fake.Created()))
	}

	// 场景 3：连续多块盘全部 ErrDiskInUse 耗尽重试上限 -> 实例失败但绝不惩罚模板冷却。
	tplExhaust := h.addCacheDiskTemplate(prov.ID, "linux-busy-exhaust", 5, 60, `{"zones":["us-central1-a"]}`)
	var busyNames []string
	for i := range 5 {
		d := h.seedIdleCacheDisk(prov.ID, tplExhaust.ID, fmt.Sprintf("kiln-cache-exhaust-%08d", i), "us-central1-a", 60, testGCPDiskType, h.Now().Add(time.Duration(i)*time.Second))
		busyNames = append(busyNames, d.Name)
	}
	h.fake.SetBusyDisks(busyNames...)
	// 停用前一个模板，确保新 job 命中 tplExhaust。
	if err := h.store.SetTemplateScaleMode(ctx, tpl.ID, ScaleModeOff); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotExhaustTpl, err := h.store.GetTemplate(ctx, tplExhaust.ID)
	if err != nil || gotExhaustTpl.CooldownUntil != nil {
		t.Fatalf("ErrDiskInUse 重试耗尽绝不能惩罚模板进入冷却期：%+v err=%v", gotExhaustTpl, err)
	}
}

func TestController_CacheDiskToxicCircuitBreakerAndEnrollReset(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-toxic", true, 5)
	h.addCacheDiskTemplate(prov.ID, "linux-toxic", 2, 60, `{"zones":["us-central1-a"]}`)

	// 第 1 台 VM 原子建盘，但不 Enroll，直接 boot_timeout -> boot_failures=1，同轮由第 2 台 VM 复用。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec1 := h.fake.Created()[0].Spec
	disk, err := h.store.GetCacheDiskByName(ctx, spec1.CacheDisk.Name)
	if err != nil {
		t.Fatal(err)
	}
	origLastUsed := disk.LastUsedAt

	h.Advance(13 * time.Minute)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 2 || created[1].Spec.CacheDisk == nil || created[1].Spec.CacheDisk.Name != disk.Name {
		t.Fatalf("第 1 次 boot_timeout 后盘仍健康，应立即被第 2 台 VM 复用：%+v", created)
	}
	got1 := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskAttached, 1)
	if !got1.LastUsedAt.Equal(origLastUsed) {
		t.Fatalf("未上线 boot_timeout 不应刷新 last_used_at：orig=%s got=%s", origLastUsed, got1.LastUsedAt)
	}

	// 第 2 台 VM 成功 Enroll -> 立即清零 boot_failures=0；随后退役解绑回 idle。
	sr2 := h.enrollSimulatedRunner(created[1].Spec, 4, 8, 1)
	assertDiskStateAndFailures(t, h, disk.ID, CacheDiskAttached, 0)
	jobs := sr2.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr2.completeSuccess(jobs[0].Ref)
	sr2.retire("idle")
	h.Advance(1 * time.Minute)
	mustReconcile(t, h)
	assertDiskStateAndFailures(t, h, disk.ID, CacheDiskIdle, 0)

	// 连续 2 次 boot_timeout（中间无 Enroll）：触发毒盘熔断 -> deleting -> DeleteDisk -> deleted。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	h.Advance(13 * time.Minute)
	mustReconcile(t, h)
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	inst4, err := h.store.GetInstanceByName(ctx, h.fake.Created()[3].Spec.Name)
	if err != nil || inst4.CacheDiskID == nil || *inst4.CacheDiskID != disk.ID {
		t.Fatalf("第 4 台 VM 应复用同一块盘：%+v err=%v", inst4, err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = $2 WHERE id=$1`, inst4.ID, h.Now().Add(-15*time.Minute))
	mustReconcile(t, h)
	melted := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskDeleted, ToxicCacheDiskBootFailureThreshold)
	if melted.DeletedAt == nil || len(h.fake.Disks()) != 0 {
		t.Fatalf("毒盘应在云端彻底删除并记录 deleted_at：disk=%+v remote=%+v", melted, h.fake.Disks())
	}
}

func TestController_CacheDiskPolicyEvictionAndCap(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-policy", true, 10)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-policy", 2, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`)
	now := h.Now()

	// 1. 超过 max_instances=2：1 块 attached + 3 块 idle -> 绝不动 attached，按 last_used_at ASC 淘汰最老的 2 块 idle，保留最新 1 块 idle。
	attInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-hold-disk", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{Name: "vm-hold-disk", Zone: "us-central1-a"})
	if err := h.store.MarkInstanceBooting(ctx, attInst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/vm-hold-disk"); err != nil {
		t.Fatal(err)
	}
	attDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: attInst.ID, Name: "kiln-cache-att-00000001", SizeGB: 60, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.fake.SeedDisk(cloud.RemoteDisk{
		Name: attDisk.Name, Zone: "us-central1-a",
		Users: []string{"fake://gcp/zones/us-central1-a/instances/vm-hold-disk"},
	})
	if err := h.store.ConfirmCacheDiskAttached(ctx, attDisk.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/disks/"+attDisk.Name); err != nil {
		t.Fatal(err)
	}

	dOld1 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-old1-00000001", "us-central1-a", 60, "pd-balanced", now.Add(-3*time.Hour))
	dOld2 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-old2-00000002", "us-central1-b", 60, "pd-balanced", now.Add(-2*time.Hour))
	dKeep := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-keep-00000003", "us-central1-a", 60, "pd-balanced", now.Add(-1*time.Hour))

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{dOld1.ID, dOld2.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskDeleted {
			t.Fatalf("超上限最老 idle 盘 %d 应已被删为 deleted：%+v err=%v", id, got, err)
		}
	}
	if got, _ := h.store.GetCacheDisk(ctx, dKeep.ID); got.State != CacheDiskIdle {
		t.Fatalf("最新 idle 盘应保留：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, attDisk.ID); got.State != CacheDiskAttached {
		t.Fatalf("attached 盘绝不可被上限裁剪误伤：%+v", got)
	}

	// 2. 移除 zone -> 不在模板 zones 内的 idle 盘淘汰，在 zones 内的保留。
	dZoneB := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-zoneb-00000004", "us-central1-b", 60, "pd-balanced", now)
	updateTpl := func(mutate func(*TemplateInput)) {
		t.Helper()
		in := TemplateInput{
			ProviderID: prov.ID, Name: tpl.Name, ScaleMode: tpl.ScaleMode,
			Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
			MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: 5,
			CacheDiskEnabled: true, CacheDiskSizeGB: 60,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`),
		}
		mutate(&in)
		updated, err := h.store.UpdateTemplateGuarded(ctx, tpl.ID, in, false)
		if err != nil {
			t.Fatal(err)
		}
		tpl = updated
	}
	updateTpl(func(in *TemplateInput) {
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dKeep.ID); got.State != CacheDiskDeleted {
		t.Fatalf("移出 zone 的 idle 盘应被删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dZoneB.ID); got.State != CacheDiskIdle {
		t.Fatalf("仍在模板 zone 内的 idle 盘应保留：%+v", got)
	}

	// 3. 改 cache_disk_type -> 盘型不匹配的 idle 盘淘汰。
	updateTpl(func(in *TemplateInput) {
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dZoneB.ID); got.State != CacheDiskDeleted {
		t.Fatalf("盘型不匹配的 idle 盘应被删除：%+v", got)
	}

	// 4. 改 cache_disk_size_gb -> 容量不匹配的 idle 盘淘汰。
	dSSD := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-ssd-00000005", "us-central1-b", 60, "pd-ssd", now)
	updateTpl(func(in *TemplateInput) {
		in.CacheDiskSizeGB = 120
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dSSD.ID); got.State != CacheDiskDeleted {
		t.Fatalf("容量变更后旧 idle 盘应被删除：%+v", got)
	}

	// 5. 关闭 cache_disk_enabled -> 所有 idle 盘淘汰，且在用 VM 销毁解绑时也因不兼容直接转 deleting 并被删除。
	d120 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-120-00000006", "us-central1-b", 120, "pd-ssd", now)
	updateTpl(func(in *TemplateInput) {
		in.CacheDiskEnabled = false
		in.CacheDiskSizeGB = 0
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-b"]}`)
	})
	if err := h.store.DrainInstanceAndRunner(ctx, attInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, d120.ID); got.State != CacheDiskDeleted {
		t.Fatalf("关闭缓存盘后 idle 盘应被删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, attDisk.ID); got.State != CacheDiskDeleted {
		t.Fatalf("关闭缓存盘后原挂载盘在 VM 销毁时应直接转 deleting 并被删除：%+v", got)
	}
	if len(h.fake.Disks()) != 0 {
		t.Fatalf("云端应无任何残留磁盘：%+v", h.fake.Disks())
	}
}

func TestController_ReclaimDisksRetryAndMissingRefBackfill(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-del-retry", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-del-retry", 3, 60, `{"zones":["us-central1-a"]}`)

	// 1. DeleteDisk 遇 ErrDiskInUse / 瞬态错：保持 deleting、记录 last_error，下轮重试成功。
	dBusy := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-delbusy-00000001", "us-central1-a", 60, testGCPDiskType, h.Now())
	if err := h.store.MarkCacheDiskDeleting(ctx, dBusy.ID, "管理员手动删除"); err != nil {
		t.Fatal(err)
	}
	h.fake.SetBusyDisks(dBusy.Name)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotBusy, err := h.store.GetCacheDisk(ctx, dBusy.ID)
	if err != nil || gotBusy.State != CacheDiskDeleting || !strings.Contains(gotBusy.LastError, string(cloud.ErrDiskInUse)) {
		t.Fatalf("ErrDiskInUse 应保持 deleting 并更新 last_error：%+v err=%v", gotBusy, err)
	}
	h.fake.SetBusyDisks()
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dBusy.ID); got.State != CacheDiskDeleted {
		t.Fatalf("解除占用后下轮应删除成功：%+v", got)
	}

	// 2. deleting 盘缺少 zone/provider_ref：通过 ListDisks 反查补全并删除；云端不存在的直接标 deleted。
	var idWithRemote, idMissingRemote int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-noref-found','','',60,'pd-balanced','deleting') RETURNING id`, prov.ID, tpl.ID).Scan(&idWithRemote); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-noref-gone','','',60,'pd-balanced','deleting') RETURNING id`, prov.ID, tpl.ID).Scan(&idMissingRemote); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedDisk(cloud.RemoteDisk{Name: "kiln-cache-noref-found", Zone: "us-central1-a"})

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, idWithRemote); got.State != CacheDiskDeleted || got.Zone != "us-central1-a" || got.ProviderRef == "" {
		t.Fatalf("缺引用盘应经 ListDisks 反查补全并删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, idMissingRemote); got.State != CacheDiskDeleted {
		t.Fatalf("云端不存在的缺引用 deleting 盘应等价 404 标为 deleted：%+v", got)
	}
	if len(h.fake.Disks()) != 0 {
		t.Fatalf("远端缓存盘应已清空，残留 %+v", h.fake.Disks())
	}
}

func TestController_RetentionExpiresIdleDiskAndWakesController(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(cfg *ControllerConfig) {
		cfg.Interval = time.Hour
	})
	ctx := t.Context()

	prov := h.addProvider("gcp-ret-disk", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-ret-disk", 3, 60, `{"zones":["us-central1-a"]}`)

	expiredDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-expired-00000001", "us-central1-a", 60, testGCPDiskType, time.Now().Add(-13*time.Hour))
	freshDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-fresh-00000002", "us-central1-a", 60, testGCPDiskType, time.Now())

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ctrl.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	collector := retention.New(retention.Config{Retention: 12 * time.Hour}, retention.Deps{
		DB:   h.db,
		CAS:  h.cas,
		Logs: h.logs,
		Log:  slog.New(slog.DiscardHandler),
		Purgers: []retention.Purger{
			purgerFunc(func(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
				res, err := h.store.Purge(ctx, cutoff)
				if res["cloud_cache_disks_expired"] > 0 {
					h.hub.All()
				}
				return res, err
			}),
		},
	})
	res, err := collector.Collect(ctx)
	if err != nil {
		t.Fatalf("retention.Collect：%v", err)
	}
	if res.Domains["cloud_cache_disks_expired"] != 1 {
		t.Fatalf("retention 应标记 1 块过期缓存盘，实际 %+v", res.Domains)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := h.store.GetCacheDisk(ctx, expiredDisk.ID)
		if err == nil && got.State == CacheDiskDeleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("唤醒后控制器未在 5s 内删除过期缓存盘：%+v err=%v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gotFresh, _ := h.store.GetCacheDisk(ctx, freshDisk.ID); gotFresh.State != CacheDiskIdle {
		t.Fatalf("未过期的 idle 盘不应被删除：%+v", gotFresh)
	}
	if disks := h.fake.Disks(); len(disks) != 1 || disks[0].Name != freshDisk.Name {
		t.Fatalf("云端应仅保留未过期盘 %s，实际 %+v", freshDisk.Name, disks)
	}
}

type purgerFunc func(ctx context.Context, cutoff time.Time) (map[string]int64, error)

func (f purgerFunc) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	return f(ctx, cutoff)
}

func TestController_OrphanCacheDiskReconciliation(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-orphan-disk", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-orphan-disk", 3, 60, `{"zones":["us-central1-a"]}`)
	now := h.Now()

	// 在册非终态盘：绝不清理。
	h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-tracked-00000001", "us-central1-a", 60, testGCPDiskType, now.Add(-10*time.Minute))
	// 其余 4 块远端盘不在 DB 非终态集合中：
	h.fake.SeedDisks(
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-stale",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-5 * time.Minute),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-in-use",
			Zone:      "us-central1-a",
			Users:     []string{"fake://gcp/zones/us-central1-a/instances/vm-using"},
			CreatedAt: now.Add(-10 * time.Minute),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-fresh",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-30 * time.Second),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-other-cluster",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-10 * time.Minute),
			Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "other", "kiln-disk-role": "cache"},
		},
	)

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, d := range h.fake.Disks() {
		remaining[d.Name] = true
	}
	if remaining["kiln-cache-orphan-stale"] {
		t.Fatal("超过宽限期且无用户的孤儿缓存盘应被清理")
	}
	for _, keep := range []string{"kiln-cache-tracked-00000001", "kiln-cache-orphan-in-use", "kiln-cache-orphan-fresh", "kiln-cache-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("盘 %s 不应被清理，当前存活 %+v", keep, remaining)
		}
	}

	// 推进时钟越过 OrphanInterval 与 OrphanGrace：新生孤儿盘现应被周期对账清理，挂机盘仍被跳过。
	h.Advance(6 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining = map[string]bool{}
	for _, d := range h.fake.Disks() {
		remaining[d.Name] = true
	}
	if remaining["kiln-cache-orphan-fresh"] {
		t.Fatal("宽限期过后孤儿盘 kiln-cache-orphan-fresh 应被清理")
	}
	for _, keep := range []string{"kiln-cache-tracked-00000001", "kiln-cache-orphan-in-use", "kiln-cache-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("盘 %s 仍应保留，当前存活 %+v", keep, remaining)
		}
	}
	for _, del := range h.fake.DeletedDisks() {
		if del.Name == "kiln-cache-orphan-in-use" || del.Name == "kiln-cache-tracked-00000001" || del.Name == "kiln-cache-other-cluster" {
			t.Fatalf("不应向保留盘发起 DeleteDisk 请求：%+v", del)
		}
	}
}

func TestParseTemplateCacheConfigAndDiskNaming(t *testing.T) {
	t.Parallel()
	gcpDrv := fakecloud.NewDriver(cloud.KindGCP)
	awsDrv := fakecloud.NewDriver(cloud.Kind("aws"))
	awsDrv.DefaultDiskType = "gp3"
	ctrl := &Controller{registry: cloud.NewRegistry(gcpDrv, awsDrv)}

	cfg1 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"zones":[" us-central1-a ","us-central1-a","us-central1-b"]}`))
	if cfg1.DiskType != testGCPDiskType || !slices.Equal(cfg1.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("GCP 历史空 disk_type 应经驱动回退 pd-balanced 且去重 zones：%+v", cfg1)
	}
	cfg2 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"disk_type":"hyperdisk-balanced","zones":["us-central1-a"]}`))
	if cfg2.DiskType != "hyperdisk-balanced" {
		t.Fatalf("未填 cache_disk_type 时应继承 disk_type：%+v", cfg2)
	}
	cfg3 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-a"]}`))
	if cfg3.DiskType != "pd-ssd" {
		t.Fatalf("显式 cache_disk_type 应覆盖 disk_type：%+v", cfg3)
	}
	cfg4 := ctrl.parseTemplateCacheConfig("aws", json.RawMessage(`{"zones":["us-east-1a"]}`))
	if cfg4.DiskType != "gp3" || !slices.Equal(cfg4.Zones, []string{"us-east-1a"}) {
		t.Fatalf("自定义 AWS 驱动应回退其默认盘型 gp3：%+v", cfg4)
	}
	cfg5 := ctrl.parseTemplateCacheConfig("other", json.RawMessage(`{"zones":["z1"]}`))
	if cfg5.DiskType != "" || !slices.Equal(cfg5.Zones, []string{"z1"}) {
		t.Fatalf("未注册驱动空 disk_type 不应套用任何厂商默认值：%+v", cfg5)
	}

	for _, tplName := range []string{
		"Linux_C4A_Spot",
		strings.Repeat("very-long-template-name-", 5),
		"---中文---",
	} {
		got := generateCacheDiskName(tplName)
		if !strings.HasPrefix(got, cacheDiskNamePrefix) || len(got) > maxInstanceNameLen {
			t.Fatalf("generateCacheDiskName(%q) = %q（len=%d）不符合前缀或 63 字节上限", tplName, got, len(got))
		}
	}
}
