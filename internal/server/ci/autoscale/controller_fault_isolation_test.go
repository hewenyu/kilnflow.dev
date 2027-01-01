package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func assertCleanIdleDisk(t *testing.T, h *controllerHarness, diskID int64, msg string) {
	t.Helper()
	got, err := h.store.GetCacheDisk(t.Context(), diskID)
	if err != nil || got.State != CacheDiskIdle || got.LastError != "" || got.DeletionReason != "" {
		t.Fatalf("%s：%+v err=%v", msg, got, err)
	}
}

func TestController_CacheDiskFaultIsolationAndZoneFallbackNotes(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-iso", true, 10)
	tplCache := h.addCacheDiskTemplate(prov.ID, "linux-iso-cache", 5, 80, `{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`)

	// 1. 挂盘复用遇可用区缺货：盘退回 idle 且 last_error 保持清空，实例在 B 区启动并记录 zone_fallback_note，last_error 为空。
	oldUsed := h.Now().Add(-2 * time.Hour)
	diskA := h.seedIdleCacheDisk(prov.ID, tplCache.ID, "kiln-cache-iso-a-00000001", "us-central1-a", 80, "pd-balanced", oldUsed)
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	assertCleanIdleDisk(t, h, diskA.ID, "可用区缺货绝不能污染空闲缓存盘 last_error")
	recent, err := h.store.ListRecentInstances(ctx, 5)
	if err != nil || len(recent) != 1 {
		t.Fatalf("期望 1 条实例记录：%+v err=%v", recent, err)
	}
	if recent[0].State != InstanceBooting || recent[0].Zone != "us-central1-b" || recent[0].LastError != "" || recent[0].ZoneFallbackNote != "us-central1-a(stockout) -> us-central1-b" {
		t.Fatalf("换区成功实例应写 zone_fallback_note 且清空 last_error：%+v", recent[0])
	}

	// 2. 挂盘复用遇非盘建机错误（ErrAuth）：盘退回 idle 且 last_error 仍保持清空。
	h.fake.SetStockoutZones()
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "iam denied"})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	assertCleanIdleDisk(t, h, diskA.ID, "ErrAuth 非盘建机错误绝不能污染空闲缓存盘 last_error")

	// 3. 挂盘复用遇 A 区配额不足 + B 区新建盘缺货：全区失败，实例记录完整轨迹并聚合至 last_error，新建失败盘 deletion_reason=create_failed。
	h.fake.SetFailCreate(nil)
	h.Advance(10 * time.Minute)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	fp := baseDrv.Provider()
	fp.SetNow(h.Now)
	fp.SeedDisk(cloud.RemoteDisk{Name: diskA.Name, Zone: "us-central1-a", ProviderRef: diskA.ProviderRef})
	h.ctrl.registry = cloud.NewRegistry(&hookCloudDriver{
		base: baseDrv,
		onOpen: func(_ []byte, base cloud.Provider) cloud.Provider {
			dp, _ := base.(cloud.CacheDiskProvider)
			return &hookCloudProvider{
				Provider: base,
				diskProv: dp,
				onCreate: func(_ context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
					if len(spec.CandidateZones) == 1 && spec.CandidateZones[0] == "us-central1-a" {
						return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrQuota, Message: "quota exceeded in a"}
					}
					return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrStockout, Message: "stockout in b"}
				},
			}
		},
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	assertCleanIdleDisk(t, h, diskA.ID, "配额不足回退后盘应保持干净 idle")
	recent, err = h.store.ListRecentInstances(ctx, 5)
	if err != nil || len(recent) == 0 {
		t.Fatalf("查询实例失败：%v", err)
	}
	wantNote := "us-central1-a(quota) -> us-central1-b(stockout)"
	if failedInst := recent[0]; failedInst.State != InstanceFailed || failedInst.ZoneFallbackNote != wantNote || !strings.Contains(failedInst.LastError, wantNote) {
		t.Fatalf("全区失败应聚合轨迹至 zone_fallback_note 与 last_error：%+v", failedInst)
	}
	assertHasCreateFailedDisk(t, h, "stockout in b")
}

func assertHasCreateFailedDisk(t *testing.T, h *controllerHarness, errSubstr string) {
	t.Helper()
	allDisks, err := h.store.ListCacheDisks(t.Context(), true, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range allDisks {
		if d.State == CacheDiskFailed && d.DeletionReason == DiskDeletionCreateFailed && strings.Contains(d.LastError, errSubstr) {
			return
		}
	}
	t.Fatalf("未建出的失败缓存盘应带 deletion_reason=%q 与建机错误详情：%+v", DiskDeletionCreateFailed, allDisks)
}

func TestController_NoCacheDiskZoneFallbackNoteOnSuccessAndFailure(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-nocache-fb", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-nocache-fb",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		Spot:           true,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a","us-central1-b"]}`),
	})

	// 1. A 区缺货 -> B 区成功：记录 zone_fallback_note，last_error 为空。
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	recent, err := h.store.ListRecentInstances(ctx, 5)
	if err != nil || len(recent) != 1 {
		t.Fatalf("期望 1 条实例：%+v err=%v", recent, err)
	}
	if recent[0].State != InstanceBooting || recent[0].Zone != "us-central1-b" || recent[0].LastError != "" || recent[0].ZoneFallbackNote != "us-central1-a(stockout) -> us-central1-b" {
		t.Fatalf("无缓存盘模板换区成功应记录 zone_fallback_note：%+v", recent[0])
	}

	// 2. A/B 全区缺货：记录完整尝试轨迹。
	h.fake.SetStockoutZones("us-central1-a", "us-central1-b")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	recent, err = h.store.ListRecentInstances(ctx, 5)
	if err != nil || len(recent) != 2 {
		t.Fatalf("期望 2 条实例：%+v err=%v", recent, err)
	}
	failed := recent[0]
	if failed.State != InstanceFailed || !strings.Contains(failed.ZoneFallbackNote, "us-central1-a(stockout)") || !strings.Contains(failed.ZoneFallbackNote, "us-central1-b(stockout)") || !strings.Contains(failed.LastError, failed.ZoneFallbackNote) {
		t.Fatalf("无缓存盘模板全区失败应记录完整轨迹：%+v", failed)
	}
}

func TestController_CacheDiskPolicyDeletionReasonsWithoutLastErrorPollution(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-reason", true, 10)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-reason", 1, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)
	now := h.Now()

	dOld := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-cap-old-00000001", "us-central1-a", 60, "pd-balanced", now.Add(-2*time.Hour))
	dKeep := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-cap-new-00000002", "us-central1-a", 60, "pd-balanced", now.Add(-1*time.Hour))
	dMismatch := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-mismatch-00000003", "us-central1-b", 60, "pd-balanced", now)

	mustReconcile(t, h)

	gotOld, err := h.store.GetCacheDisk(ctx, dOld.ID)
	if err != nil || gotOld.State != CacheDiskDeleted || gotOld.DeletionReason != DiskDeletionPoolCap || gotOld.LastError != "" {
		t.Fatalf("超池上限淘汰应记录 deletion_reason=%q 且 last_error 为空：%+v err=%v", DiskDeletionPoolCap, gotOld, err)
	}
	gotMis, err := h.store.GetCacheDisk(ctx, dMismatch.ID)
	if err != nil || gotMis.State != CacheDiskDeleted || gotMis.DeletionReason != DiskDeletionConfigMismatch || gotMis.LastError != "" {
		t.Fatalf("配置不匹配淘汰应记录 deletion_reason=%q 且 last_error 为空：%+v err=%v", DiskDeletionConfigMismatch, gotMis, err)
	}
	if gotKeep, err := h.store.GetCacheDisk(ctx, dKeep.ID); err != nil || gotKeep.State != CacheDiskIdle || gotKeep.DeletionReason != "" || gotKeep.LastError != "" {
		t.Fatalf("保留盘应维持干净 idle：%+v err=%v", gotKeep, err)
	}
}

func TestController_MultiGCPFastFailoverSameReconcilePass(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	fakeP1 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP1.SetNow(h.Now)
	fakeP1.SetStockoutZones("us-central1-a")

	fakeP2 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP2.SetNow(h.Now)

	h.ctrl = NewController(ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 10,
		PublicURL:          "https://ci.example.com",
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}, ControllerDeps{
		DB:       h.db,
		Store:    h.store,
		Registry: cloud.NewRegistry(&multiProjectFakeDriver{providers: map[string]*fakecloud.Provider{"proj-1": fakeP1, "proj-2": fakeP2}}),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	p1, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-1", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"proj-1"}`), Credentials: []byte(`{"client_email":"a@p1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-2", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"proj-2"}`), Credentials: []byte(`{"client_email":"b@p2"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl1 := h.addCacheDiskTemplate(p1.ID, "linux-gcp-1", 4, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)
	tpl2 := h.addCacheDiskTemplate(p2.ID, "linux-gcp-2", 4, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)

	// 单次 ReconcileOnce：gcp-1 全区缺货进入冷却，同轮立即重算并切换到 gcp-2 成功开机。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	gotT1, err := h.store.GetTemplate(ctx, tpl1.ID)
	if err != nil || gotT1.CooldownUntil == nil {
		t.Fatalf("gcp-1 模板应进入冷却期：%+v err=%v", gotT1, err)
	}
	gotT2, err := h.store.GetTemplate(ctx, tpl2.ID)
	if err != nil || gotT2.CooldownUntil != nil {
		t.Fatalf("gcp-2 模板不应冷却：%+v err=%v", gotT2, err)
	}
	if len(fakeP2.Created()) != 1 {
		t.Fatalf("同轮应立即故障切换到 gcp-2 并创建 1 台实例，实际 created=%+v", fakeP2.Created())
	}
	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].ProviderID != p2.ID || active[0].State != InstanceBooting {
		t.Fatalf("活跃实例应位于 gcp-2 且为 booting：%+v err=%v", active, err)
	}
}

func TestController_MultiGCPFastFailoverBoundedRounds(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	providers := map[string]*fakecloud.Provider{}
	for i := range 6 {
		fp := fakecloud.NewProvider(cloud.KindGCP)
		fp.SetNow(h.Now)
		fp.SetStockoutZones("us-central1-a")
		providers[fmt.Sprintf("proj-b-%d", i)] = fp
	}
	h.ctrl = NewController(ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 10,
		PublicURL:          "https://ci.example.com",
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}, ControllerDeps{
		DB:       h.db,
		Store:    h.store,
		Registry: cloud.NewRegistry(&multiProjectFakeDriver{providers: providers}),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})
	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		p, err := h.store.CreateProvider(ctx, ProviderInput{
			Name: fmt.Sprintf("gcp-b-%d", i), Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 2,
			Config: json.RawMessage(fmt.Sprintf(`{"project_id":"proj-b-%d"}`, i)), Credentials: []byte(`{"client_email":"x@y"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		h.addTemplate(TemplateInput{
			ProviderID: p.ID, Name: fmt.Sprintf("tpl-b-%d", i), ScaleMode: ScaleModeAuto,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
			CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 2,
			ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
		})
	}

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	totalCalls := 0
	for _, fp := range providers {
		totalCalls += fp.Counts().Create
	}
	// 1 轮首算 + 最多 4 轮额外 failover = 5 次尝试（受上界约束，不无限循环）。
	if totalCalls != 1+maxScaleFailoverExtraRounds {
		t.Fatalf("全失败场景单轮应受 maxScaleFailoverExtraRounds 限制为 %d 次尝试，实际 %d", 1+maxScaleFailoverExtraRounds, totalCalls)
	}
}

func TestPlan_MultiGCPWarmDiskTieBreakerOnEqualAndZeroCost(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	mkInput := func(cost1, cost2 float64) PlanInput {
		return PlanInput{
			GlobalEnabled:      true,
			GlobalMaxInstances: 10,
			Now:                now,
			Providers: []ProviderSnapshot{
				{ID: 1, Name: "gcp-1", Kind: "gcp", Enabled: true, MaxInstances: 5},
				{ID: 2, Name: "gcp-2", Kind: "gcp", Enabled: true, MaxInstances: 5},
			},
			Templates: []TemplateSnapshot{
				{
					ID: 10, ProviderID: 1, Name: "gcp1-4c", ScaleMode: ScaleModeAuto,
					Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
					CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, HourlyCostUSD: cost1,
					Priority: 100, MaxInstances: 4, CacheDiskEnabled: true, CacheDiskSizeGB: 60,
					CacheDiskType: "pd-balanced", ArchKey: "linux/amd64", Zones: []string{"us-central1-a"},
				},
				{
					ID: 20, ProviderID: 2, Name: "gcp2-4c", ScaleMode: ScaleModeAuto,
					Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
					CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, HourlyCostUSD: cost2,
					Priority: 100, MaxInstances: 4, CacheDiskEnabled: true, CacheDiskSizeGB: 60,
					CacheDiskType: "pd-balanced", ArchKey: "linux/amd64", Zones: []string{"us-central1-a"},
				},
			},
			WarmCacheDisks: []WarmCacheDiskSnapshot{
				{ProviderID: 2, ArchKey: "linux/amd64", DiskType: "pd-balanced", SizeGB: 60, Zone: "us-central1-a", LastRepoID: 42},
			},
			PendingJobs: []PendingJob{
				{ID: 1001, RepoID: 42, CreatedAt: now, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8*testGiB)},
			},
		}
	}

	// 零价多账号同规格模板：即便 gcp-1 的 ID 更小，也应优先选择拥有热盘的 gcp-2。
	outZero := Plan(mkInput(0, 0))
	if len(outZero.Actions) != 1 || outZero.Actions[0].ProviderID != 2 || outZero.Actions[0].TemplateID != 20 {
		t.Fatalf("零价多账号同规格时应优先选有热盘的 gcp-2，实际 %+v", outZero.Actions)
	}

	// 价格明显更低的模板仍优先于高价热盘模板（验证热盘决胜严格位于 unitCost 之后）。
	outCheaper := Plan(mkInput(0.05, 0.50))
	if len(outCheaper.Actions) != 1 || outCheaper.Actions[0].ProviderID != 1 || outCheaper.Actions[0].TemplateID != 10 {
		t.Fatalf("更低单价模板应优先于高价热盘模板，实际 %+v", outCheaper.Actions)
	}
}
