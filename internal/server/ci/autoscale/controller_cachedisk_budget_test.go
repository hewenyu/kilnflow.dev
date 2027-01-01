package autoscale

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestStoreProviderAndGlobalIdleCacheDiskBudget(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	// 全局预算未配置时返回 nil；支持 0、正数、nil 清除与负数拦截。
	if got, err := s.GlobalMaxIdleCacheDisks(ctx); err != nil || got != nil {
		t.Fatalf("默认全局空闲盘预算应为 nil：got=%v err=%v", got, err)
	}
	if err := s.SetGlobalMaxIdleCacheDisks(ctx, new(-1)); err == nil {
		t.Fatal("负数全局空闲盘预算应返回错误")
	}
	for _, want := range []int{0, 6} {
		if err := s.SetGlobalMaxIdleCacheDisks(ctx, new(want)); err != nil {
			t.Fatalf("写入全局预算 %d 失败：%v", want, err)
		}
		got, err := s.GlobalMaxIdleCacheDisks(ctx)
		if err != nil || got == nil || *got != want {
			t.Fatalf("读回全局预算不符：got=%v want=%d err=%v", got, want, err)
		}
	}
	if err := s.SetGlobalMaxIdleCacheDisks(ctx, nil); err != nil {
		t.Fatalf("清空全局预算失败：%v", err)
	}
	if got, err := s.GlobalMaxIdleCacheDisks(ctx); err != nil || got != nil {
		t.Fatalf("清空后全局预算应为 nil：got=%v err=%v", got, err)
	}

	// 云账号级 max_idle_cache_disks 支持 nil/0/N 与负数拦截。
	if _, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-bad-budget", Kind: "gcp", Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(-1), CredentialsHint: "wif:bad",
	}); err == nil {
		t.Fatal("负数云账号空闲盘预算应拒绝创建")
	}
	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-ok-budget", Kind: "gcp", Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(0), CredentialsHint: "wif:ok",
	})
	if err != nil || p.MaxIdleCacheDisks == nil || *p.MaxIdleCacheDisks != 0 {
		t.Fatalf("创建云账号 budget=0 异常：%+v err=%v", p, err)
	}
	upd, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(5), CredentialsHint: "wif:ok",
	}, false)
	if err != nil || upd.MaxIdleCacheDisks == nil || *upd.MaxIdleCacheDisks != 5 {
		t.Fatalf("更新云账号 budget=5 异常：%+v err=%v", upd, err)
	}
	cleared, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: nil, CredentialsHint: "wif:ok",
	}, false)
	if err != nil || cleared.MaxIdleCacheDisks != nil {
		t.Fatalf("重置云账号 budget=nil 异常：%+v err=%v", cleared, err)
	}
}

func seedPlatformMatrixTemplates(t *testing.T, h *controllerHarness, provID int64, maxInst int) map[string]*CloudTemplate {
	t.Helper()
	platforms := []struct {
		key  string
		plat string
		exec []string
	}{
		{"amd64", "linux/amd64", []string{"oci", "host"}},
		{"arm64", "linux/arm64", []string{"oci", "host"}},
		{"win", "windows/amd64", []string{"host"}},
	}
	sizes := []struct {
		name string
		cpu  float64
		mem  int64
	}{
		{"2c", 2, 4 * testGiB},
		{"4c", 4, 8 * testGiB},
		{"8c", 8, 16 * testGiB},
	}
	out := map[string]*CloudTemplate{}
	for _, p := range platforms {
		for _, sz := range sizes {
			tpl := h.addTemplate(TemplateInput{
				ProviderID:       provID,
				Name:             fmt.Sprintf("%s-%s", p.key, sz.name),
				ScaleMode:        ScaleModeAuto,
				Platforms:        []string{p.plat},
				Executors:        p.exec,
				CPU:              sz.cpu,
				MemoryBytes:      sz.mem,
				Spot:             true,
				MaxInstances:     maxInst,
				CacheDiskEnabled: true,
				CacheDiskSizeGB:  60,
				ProviderConfig:   json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
			})
			out[p.key+"-"+sz.name] = tpl
		}
	}
	return out
}

func seedIdleDiskWithArch(t *testing.T, h *controllerHarness, provID, tplID int64, name, archKey, zone string, lastUsed time.Time) *CloudCacheDisk {
	t.Helper()
	d := h.seedIdleCacheDisk(provID, tplID, name, zone, 60, "pd-balanced", lastUsed)
	h.exec(`UPDATE cloud_cache_disks SET arch_key=$2 WHERE id=$1`, d.ID, archKey)
	got, err := h.store.GetCacheDisk(t.Context(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestController_ProviderIdleBudgetDefaultAndExplicitCaps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	runCase := func(name string, budget *int, wantKept map[string]bool) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newControllerHarness(t)
			prov, err := h.store.CreateProvider(ctx, ProviderInput{
				Name: "gcp-matrix", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 3,
				MaxIdleCacheDisks: budget,
				Config:            json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
				Credentials:       []byte(`{"client_email":"sa@demo"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			tpls := seedPlatformMatrixTemplates(t, h, prov.ID, 3)
			base := h.Now().Add(-30 * time.Minute)

			// 模拟依次出现 3 -> 3 -> 2 峰值后全部释放回 idle。
			amd1 := seedIdleDiskWithArch(t, h, prov.ID, tpls["amd64-2c"].ID, "d-amd-1", "linux/amd64", "us-central1-a", base.Add(1*time.Minute))
			amd2 := seedIdleDiskWithArch(t, h, prov.ID, tpls["amd64-4c"].ID, "d-amd-2", "linux/amd64", "us-central1-a", base.Add(2*time.Minute))
			amd3 := seedIdleDiskWithArch(t, h, prov.ID, tpls["amd64-8c"].ID, "d-amd-3", "linux/amd64", "us-central1-a", base.Add(3*time.Minute))

			arm1 := seedIdleDiskWithArch(t, h, prov.ID, tpls["arm64-2c"].ID, "d-arm-1", "linux/arm64", "us-central1-a", base.Add(4*time.Minute))
			arm2 := seedIdleDiskWithArch(t, h, prov.ID, tpls["arm64-4c"].ID, "d-arm-2", "linux/arm64", "us-central1-a", base.Add(5*time.Minute))
			arm3 := seedIdleDiskWithArch(t, h, prov.ID, tpls["arm64-8c"].ID, "d-arm-3", "linux/arm64", "us-central1-a", base.Add(6*time.Minute))

			win1 := seedIdleDiskWithArch(t, h, prov.ID, tpls["win-4c"].ID, "d-win-1", "windows/amd64", "us-central1-a", base.Add(7*time.Minute))
			win2 := seedIdleDiskWithArch(t, h, prov.ID, tpls["win-8c"].ID, "d-win-2", "windows/amd64", "us-central1-a", base.Add(8*time.Minute))

			mustReconcile(t, h)

			for _, d := range []*CloudCacheDisk{amd1, amd2, amd3, arm1, arm2, arm3, win1, win2} {
				got, err := h.store.GetCacheDisk(ctx, d.ID)
				if err != nil {
					t.Fatal(err)
				}
				if wantKept[d.Name] {
					if got.State != CacheDiskIdle || got.DeletionReason != "" || got.LastError != "" {
						t.Errorf("盘 %s 应保留为干净 idle，实际 %+v", d.Name, got)
					}
					continue
				}
				if got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionAccountBudget || got.LastError != "" {
					t.Errorf("盘 %s 应按 %s 淘汰为 deleted 且不污染 last_error，实际 %+v", d.Name, DiskDeletionAccountBudget, got)
				}
			}
		})
	}

	// 默认 budget=nil 跟随 max_instances=3：每平台严格保底 1 块最热盘。
	runCase("default_budget_3", nil, map[string]bool{
		"d-amd-3": true, "d-arm-3": true, "d-win-2": true,
	})
	// 显式 budget=5：3 块 rank-0 + 2 块最新 rank-1（arm2, win1）。
	runCase("explicit_budget_5", new(5), map[string]bool{
		"d-amd-3": true, "d-arm-3": true, "d-win-2": true, "d-arm-2": true, "d-win-1": true,
	})
	// 显式 budget=2：保留最近活跃的 2 个平台（arm3, win2）。
	runCase("explicit_budget_2", new(2), map[string]bool{
		"d-arm-3": true, "d-win-2": true,
	})
}

func TestController_SerialCrossSpecReuseSingleDisk(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-serial", true, 3)
	for _, sz := range []struct {
		name string
		cpu  float64
		mem  int64
	}{
		{"amd-2c", 2, 4 * testGiB},
		{"amd-4c", 4, 8 * testGiB},
		{"amd-8c", 8, 16 * testGiB},
	} {
		h.addTemplate(TemplateInput{
			ProviderID: prov.ID, Name: sz.name, ScaleMode: ScaleModeAuto,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
			CPU: sz.cpu, MemoryBytes: sz.mem, Spot: true, HourlyCostUSD: sz.cpu * 0.05,
			MaxInstances: 3, CacheDiskEnabled: true, CacheDiskSizeGB: 60,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
		})
	}

	var firstDiskID int64
	for i, reqSpec := range []struct {
		cpu float64
		mem int64
	}{{2, 4}, {4, 8}, {8, 16}} {
		jobID := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, reqSpec.cpu, reqSpec.mem, false)
		mustReconcile(t, h)

		created := h.fake.Created()
		if len(created) != i+1 {
			t.Fatalf("第 %d 轮应累计创建 %d 台实例，实际 %d", i+1, i+1, len(created))
		}
		spec := created[i].Spec
		inst, err := h.store.GetInstanceByName(ctx, spec.Name)
		if err != nil || inst.CacheDiskID == nil {
			t.Fatalf("第 %d 轮实例未挂载缓存盘：%+v err=%v", i+1, inst, err)
		}
		if i == 0 {
			firstDiskID = *inst.CacheDiskID
		} else if *inst.CacheDiskID != firstDiskID {
			t.Fatalf("第 %d 轮跨规格串行应复用同一块盘 %d，实际 %d", i+1, firstDiskID, *inst.CacheDiskID)
		}

		sr := h.enrollSimulatedRunner(spec, reqSpec.cpu, reqSpec.mem, 1)
		jobs := sr.acquire()
		if len(jobs) != 1 || jobs[0].JobId != jobID {
			t.Fatalf("第 %d 轮应领到 job %d，实际 %+v", i+1, jobID, jobs)
		}
		sr.completeSuccess(jobs[0].Ref)
		sr.retire("idle")
		h.Advance(2 * time.Minute)
		mustReconcile(t, h)
	}

	allDisks, err := h.store.ListCacheDisks(ctx, true, 10)
	if err != nil || len(allDisks) != 1 || allDisks[0].ID != firstDiskID || allDisks[0].State != CacheDiskIdle {
		t.Fatalf("三档跨规格串行执行应始终只存在 1 块盘并保持 idle：%+v err=%v", allDisks, err)
	}
}

func TestController_ConcurrentExclusiveZoneFallbackAndActiveNeverEvicted(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGlobalMaxIdleCacheDisks(ctx, new(0)); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-zero-idle", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(0),
		Config:            json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
		Credentials:       []byte(`{"client_email":"sa@demo"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-excl", 3, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`)

	// 预先存在 1 块 A 区 idle 盘；A 区缺货时任务 1 换区 B 新建盘，任务 2 也独占 B 区新建盘，
	// 预算为 0 仅淘汰未占用的 A 区 idle 盘，绝不误伤 creating/attached 盘。
	idleA := seedIdleDiskWithArch(t, h, prov.ID, tpl.ID, "d-idle-a", "linux/amd64", "us-central1-a", h.Now().Add(-time.Hour))
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 2 {
		t.Fatalf("应并发拉起 2 台 B 区实例：%+v err=%v", active, err)
	}
	if active[0].CacheDiskID == nil || active[1].CacheDiskID == nil || *active[0].CacheDiskID == *active[1].CacheDiskID {
		t.Fatalf("两台并发实例必须独占不同缓存盘：%+v", active)
	}
	for _, inst := range active {
		d, err := h.store.GetCacheDisk(ctx, *inst.CacheDiskID)
		if err != nil || d.State != CacheDiskAttached || d.Zone != "us-central1-b" {
			t.Fatalf("活跃 attached 盘绝不可被 0 预算淘汰：%+v err=%v", d, err)
		}
	}
	gotIdleA, err := h.store.GetCacheDisk(ctx, idleA.ID)
	if err != nil || gotIdleA.State != CacheDiskDeleted || gotIdleA.DeletionReason != DiskDeletionAccountBudget {
		t.Fatalf("无人认领的 A 区 idle 盘应被 0 预算回收：%+v err=%v", gotIdleA, err)
	}
}

func TestController_AntiThrashingScaleUpReclaimsAndPendingDemandProtects(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-antithrash", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 2,
		MaxIdleCacheDisks: new(1),
		Config:            json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
		Credentials:       []byte(`{"client_email":"sa@demo"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	tplAmd := h.addCacheDiskTemplate(prov.ID, "linux-amd", 2, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)
	tplArm := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-arm", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 2,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})

	// (a) 防先删再建：账号预算=1，同时有 2 块 AMD64 idle 盘与 2 个新 AMD64 pending 任务；
	// scaleUp 必须在预算淘汰前先认领 2 块热盘，零删盘、零重建盘。
	d1 := seedIdleDiskWithArch(t, h, prov.ID, tplAmd.ID, "d-hot-1", "linux/amd64", "us-central1-a", h.Now().Add(-2*time.Minute))
	d2 := seedIdleDiskWithArch(t, h, prov.ID, tplAmd.ID, "d-hot-2", "linux/amd64", "us-central1-a", h.Now().Add(-1*time.Minute))
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	if len(h.fake.DeletedDisks()) != 0 {
		t.Fatalf("scaleUp 先认领热盘后不应删除任何盘，实际删除 %+v", h.fake.DeletedDisks())
	}
	for _, id := range []int64{d1.ID, d2.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskAttached {
			t.Fatalf("热盘 %d 应已被新实例复用挂载，实际 %+v err=%v", id, got, err)
		}
	}

	// (b) 排队需求保护：当前 2 台 AMD64 实例占满 max_instances=2，另有 2 块 ARM64 idle 盘且队列有 2 个被配额阻塞的 ARM64 pending 任务；
	// 虽然预算为 1 且全局预算也为 1，但 2 块 ARM64 idle 盘均受排队需求保护不得淘汰。
	if err := h.store.SetGlobalMaxIdleCacheDisks(ctx, new(1)); err != nil {
		t.Fatal(err)
	}
	arm1 := seedIdleDiskWithArch(t, h, prov.ID, tplArm.ID, "d-arm-prot-1", "linux/arm64", "us-central1-a", h.Now().Add(-2*time.Minute))
	arm2 := seedIdleDiskWithArch(t, h, prov.ID, tplArm.ID, "d-arm-prot-2", "linux/arm64", "us-central1-a", h.Now().Add(-1*time.Minute))
	h.addPendingJob("linux/arm64", workflow.ExecutorOCI, 4, 8, false)
	h.addPendingJob("linux/arm64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	for _, id := range []int64{arm1.ID, arm2.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskIdle {
			t.Fatalf("受 pending 排队需求保护的盘 %d 不得被预算淘汰：%+v err=%v", id, got, err)
		}
	}
}

func newMultiAccountBudgetHarness(t *testing.T, projects ...string) (*controllerHarness, map[string]*fakecloud.Provider) {
	t.Helper()
	h := newControllerHarness(t)
	provs := make(map[string]*fakecloud.Provider, len(projects))
	for _, proj := range projects {
		fp := fakecloud.NewProvider(cloud.KindGCP)
		fp.SetNow(h.Now)
		provs[proj] = fp
	}
	h.ctrl = NewController(ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 20,
		PublicURL:          "https://ci.example.com",
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}, ControllerDeps{
		DB:       h.db,
		Store:    h.store,
		Registry: cloud.NewRegistry(&multiProjectFakeDriver{providers: provs}),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})
	return h, provs
}

func TestController_MultiGCPMainAndZeroBudgetOverflow(t *testing.T) {
	t.Parallel()
	h, provs := newMultiAccountBudgetHarness(t, "proj-main", "proj-over")
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	pMain, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-main", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 3, MaxIdleCacheDisks: new(3),
		Config: json.RawMessage(`{"project_id":"proj-main"}`), Credentials: []byte(`{"client_email":"m@p"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	pOver, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-overflow", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 3, MaxIdleCacheDisks: new(0),
		Config: json.RawMessage(`{"project_id":"proj-over"}`), Credentials: []byte(`{"client_email":"o@p"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = h.addTemplate(TemplateInput{
		ProviderID: pMain.ID, Name: "main-4c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, HourlyCostUSD: 0.10, Priority: 10,
		MaxInstances: 3, CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})
	_ = h.addTemplate(TemplateInput{
		ProviderID: pOver.ID, Name: "over-4c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, HourlyCostUSD: 0.15, Priority: 20,
		MaxInstances: 3, CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})

	// 4 个并发任务：3 台落在 gcp-main，1 台溢出到 gcp-overflow。
	for range 4 {
		h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	}
	mustReconcile(t, h)
	if len(provs["proj-main"].Created()) != 3 || len(provs["proj-over"].Created()) != 1 {
		t.Fatalf("突发并发应 3 台在 main + 1 台在 overflow：main=%d over=%d", len(provs["proj-main"].Created()), len(provs["proj-over"].Created()))
	}

	// 全部上线执行并退役释放回 idle -> 下轮协调 gcp-overflow 收敛到 0 块 idle，gcp-main 保留 3 块 idle。
	allSpecs := append(provs["proj-main"].Created(), provs["proj-over"].Created()...)
	for _, rec := range allSpecs {
		sr := h.enrollSimulatedRunner(rec.Spec, 4, 8, 1)
		jobs := sr.acquire()
		if len(jobs) == 1 {
			sr.completeSuccess(jobs[0].Ref)
		}
		sr.retire("idle")
	}
	h.Advance(2 * time.Minute)
	mustReconcile(t, h)

	disks, err := h.store.ListCacheDisks(ctx, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	mainIdle, overIdle, overDeleted := 0, 0, 0
	for _, d := range disks {
		switch d.ProviderID {
		case pMain.ID:
			if d.State == CacheDiskIdle {
				mainIdle++
			}
		case pOver.ID:
			if d.State == CacheDiskIdle {
				overIdle++
			}
			if d.State == CacheDiskDeleted && d.DeletionReason == DiskDeletionAccountBudget {
				overDeleted++
			}
		}
	}
	if mainIdle != 3 || overIdle != 0 || overDeleted != 1 {
		t.Fatalf("突发结束后 gcp-main 应留 3 盘、gcp-overflow 应归零：mainIdle=%d overIdle=%d overDeleted=%d", mainIdle, overIdle, overDeleted)
	}
}

func TestController_MultiGCPGlobalBudgetArchFairnessAndDisabledFirst(t *testing.T) {
	t.Parallel()
	h, provs := newMultiAccountBudgetHarness(t, "proj-1", "proj-2", "proj-3", "proj-old")
	ctx := t.Context()

	mkProv := func(name, proj string, enabled bool) *CloudProvider {
		t.Helper()
		p, err := h.store.CreateProvider(ctx, ProviderInput{
			Name: name, Kind: string(cloud.KindGCP), Enabled: enabled, MaxInstances: 5,
			Config: json.RawMessage(fmt.Sprintf(`{"project_id":%q}`, proj)), Credentials: []byte(`{"client_email":"x@y"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := mkProv("gcp-1", "proj-1", true)
	p2 := mkProv("gcp-2", "proj-2", true)
	p3 := mkProv("gcp-3", "proj-3", true)
	pOld := mkProv("gcp-old", "proj-old", false)

	mkTpl := func(provID int64, name, plat string) *CloudTemplate {
		t.Helper()
		return h.addTemplate(TemplateInput{
			ProviderID: provID, Name: name, ScaleMode: ScaleModeAuto,
			Platforms: []string{plat}, Executors: []string{"host"},
			CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 4,
			CacheDiskEnabled: true, CacheDiskSizeGB: 60,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
		})
	}
	t1Amd := mkTpl(p1.ID, "p1-amd", "linux/amd64")
	t1Win := mkTpl(p1.ID, "p1-win", "windows/amd64")
	t2Amd := mkTpl(p2.ID, "p2-amd", "linux/amd64")
	t3Arm := mkTpl(p3.ID, "p3-arm", "linux/arm64")
	tOldArm := mkTpl(pOld.ID, "pold-arm", "linux/arm64")

	seedOn := func(proj string, provID, tplID int64, name, arch string, used time.Time) *CloudCacheDisk {
		t.Helper()
		ref := "fake://gcp/zones/us-central1-a/disks/" + name
		provs[proj].SeedDisk(cloud.RemoteDisk{Name: name, Zone: "us-central1-a", ProviderRef: ref, CreatedAt: used})
		var id int64
		if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
			provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state, last_used_at
		) VALUES ($1,$2,$3,'us-central1-a',$4,60,'pd-balanced',$5,'idle',$6) RETURNING id`,
			provID, tplID, name, ref, arch, used).Scan(&id); err != nil {
			t.Fatal(err)
		}
		d, err := h.store.GetCacheDisk(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	base := h.Now().Add(-30 * time.Minute)
	// 5 块空闲盘：
	// - gcp-old（已停用）的 ARM64 盘虽然最新，但不可调度必须最先淘汰；
	// - 剩余 4 块可调度盘中，gcp-2 的 AMD64 处于 globalArchRank=1，必须先于 gcp-1 更旧的唯一 Windows（globalArchRank=0）淘汰。
	d1Win := seedOn("proj-1", p1.ID, t1Win.ID, "d-p1-win", "windows/amd64", base.Add(1*time.Minute))
	d3Arm := seedOn("proj-3", p3.ID, t3Arm.ID, "d-p3-arm", "linux/arm64", base.Add(5*time.Minute))
	d2Amd := seedOn("proj-2", p2.ID, t2Amd.ID, "d-p2-amd", "linux/amd64", base.Add(8*time.Minute))
	d1Amd := seedOn("proj-1", p1.ID, t1Amd.ID, "d-p1-amd", "linux/amd64", base.Add(10*time.Minute))
	dOld := seedOn("proj-old", pOld.ID, tOldArm.ID, "d-pold-arm", "linux/arm64", base.Add(20*time.Minute))

	// 先设 global=4：必须最先淘汰已停用账号 gcp-old 的盘，保留全部 4 块启用账号盘。
	if err := h.store.SetGlobalMaxIdleCacheDisks(ctx, new(4)); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	if got, _ := h.store.GetCacheDisk(ctx, dOld.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionGlobalBudget {
		t.Fatalf("已停用账号 gcp-old 的盘应在全局预算下最先淘汰：%+v", got)
	}
	for _, keep := range []*CloudCacheDisk{d1Win, d3Arm, d2Amd, d1Amd} {
		if got, _ := h.store.GetCacheDisk(ctx, keep.ID); got.State != CacheDiskIdle {
			t.Fatalf("global=4 时启用账号盘 %s 应保留：%+v", keep.Name, got)
		}
	}

	// 再设 global=3：gcp-2 的多余 AMD64（globalArchRank=1）先于 gcp-1 唯一 Windows（globalArchRank=0）淘汰。
	if err := h.store.SetGlobalMaxIdleCacheDisks(ctx, new(3)); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	if got, _ := h.store.GetCacheDisk(ctx, d2Amd.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionGlobalBudget || got.LastError != "" {
		t.Fatalf("gcp-2 多余 AMD64 应按 %s 淘汰：%+v", DiskDeletionGlobalBudget, got)
	}
	for _, keep := range []*CloudCacheDisk{d1Win, d3Arm, d1Amd} {
		if got, _ := h.store.GetCacheDisk(ctx, keep.ID); got.State != CacheDiskIdle {
			t.Fatalf("global=3 时各架构保底盘 %s 应保留：%+v", keep.Name, got)
		}
	}
}

func TestController_BudgetSkipsCooldownAndDeletesAfterExpiry(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-cool-budget", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(1),
		Config:            json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
		Credentials:       []byte(`{"client_email":"sa@demo"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-cool", 3, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)

	base := h.Now()
	dCool := seedIdleDiskWithArch(t, h, prov.ID, tpl.ID, "d-cooling-old", "linux/amd64", "us-central1-a", base.Add(-10*time.Minute))
	dWarm := seedIdleDiskWithArch(t, h, prov.ID, tpl.ID, "d-warm-mid", "linux/amd64", "us-central1-a", base.Add(-5*time.Minute))
	dHot := seedIdleDiskWithArch(t, h, prov.ID, tpl.ID, "d-hot-new", "linux/amd64", "us-central1-a", base.Add(-1*time.Minute))
	coolUntil := base.Add(30 * time.Second)
	h.exec(`UPDATE cloud_cache_disks SET cooldown_until=$2 WHERE id=$1`, dCool.ID, coolUntil)

	// Layer 2（budget=1）：3 块盘超预算 2 块，但 dCool 处于冷却期必须跳过，仅淘汰非冷却的 dWarm 与 dHot？
	// 注意 dHot 为 rank=0、dWarm 为 rank=1、dCool 在冷却跳过 -> 仅 2 块可淘汰候选（dWarm、dHot）被淘汰以趋近预算，dCool 豁免。
	// 设 budget=2 时超预算 1 块：跳过更旧的冷却盘 dCool，仅淘汰非冷却且较旧的 dWarm，保留 dCool 与 dHot。
	if _, err := h.store.UpdateProviderGuarded(ctx, prov.ID, ProviderInput{
		Name: prov.Name, Kind: prov.Kind, Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: new(2),
		Config:            prov.Config,
		CredentialsHint:   prov.CredentialsHint,
	}, false); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	if got, _ := h.store.GetCacheDisk(ctx, dCool.ID); got.State != CacheDiskIdle {
		t.Fatalf("Layer 2 冷却中的旧盘应豁免淘汰：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dWarm.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionAccountBudget {
		t.Fatalf("Layer 2 应跳过冷却盘转而淘汰非冷却盘 dWarm：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dHot.ID); got.State != CacheDiskIdle {
		t.Fatalf("Layer 2 最新盘 dHot 应保留：%+v", got)
	}

	// Layer 3（global=0）：dCool 仍在冷却期跳过，仅淘汰非冷却的 dHot。
	if err := h.store.SetGlobalMaxIdleCacheDisks(ctx, new(0)); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	if got, _ := h.store.GetCacheDisk(ctx, dCool.ID); got.State != CacheDiskIdle {
		t.Fatalf("Layer 3 冷却中的盘仍应豁免淘汰：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dHot.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionGlobalBudget {
		t.Fatalf("Layer 3 应淘汰非冷却盘 dHot：%+v", got)
	}

	// 推进时钟越过冷却截止时间后，dCool 在下轮被 Layer 3 正常淘汰。
	h.Advance(time.Minute)
	mustReconcile(t, h)
	if got, _ := h.store.GetCacheDisk(ctx, dCool.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionGlobalBudget {
		t.Fatalf("冷却过期后 dCool 应按 %s 淘汰：%+v", DiskDeletionGlobalBudget, got)
	}
}

func TestController_Layer2UnschedulableZoneDoesNotStealProtectionOrRank(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-off-zone", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 1,
		MaxIdleCacheDisks: new(1),
		Config:            json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
		Credentials:       []byte(`{"client_email":"sa@demo"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 同池两个模板：zone-a 为 auto，zone-b 为 off；两块盘同属 (prov, linux/amd64, pd-balanced, 60)。
	tplAuto := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "amd-zone-a-auto", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 1,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})
	tplOff := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "amd-zone-b-off", ScaleMode: ScaleModeOff,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 1,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-b"]}`),
	})

	// 占满 max_instances=1 的另一架构运行中实例，并入队 1 个被阻塞的 AMD64 pending 任务，验证排队保护只落到可调度盘。
	tplArm := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "arm-busy", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 1,
		CacheDiskEnabled: false,
		ProviderConfig:   json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	busyInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tplArm.ID, Name: "vm-arm-busy", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, busyInst.ID, "us-central1-a", "fake://vm-arm-busy"); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{Name: "vm-arm-busy", Zone: "us-central1-a", ProviderRef: "fake://vm-arm-busy"})
	h.exec(`UPDATE cloud_instances SET state='online' WHERE id=$1`, busyInst.ID)

	// 同时将账号 max_instances 调为 2、budget=1，使 poolCap=2 不触发 Layer 1，严格由 Layer 2 裁决两块盘：
	// dAuto（zone-a，较旧但可调度）vs dOff（zone-b，更新但模板 off 不可调度）。
	if _, err := h.store.UpdateProviderGuarded(ctx, prov.ID, ProviderInput{
		Name: prov.Name, Kind: prov.Kind, Enabled: true, MaxInstances: 2,
		MaxIdleCacheDisks: new(1),
		Config:            prov.Config,
		CredentialsHint:   prov.CredentialsHint,
	}, false); err != nil {
		t.Fatal(err)
	}
	// 再加一台在线实例占满 prov.MaxInstances=2，使 AMD64 pending 任务被配额阻塞。
	busyInst2, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tplArm.ID, Name: "vm-arm-busy-2", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, busyInst2.ID, "us-central1-a", "fake://vm-arm-busy-2"); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{Name: "vm-arm-busy-2", Zone: "us-central1-a", ProviderRef: "fake://vm-arm-busy-2"})
	h.exec(`UPDATE cloud_instances SET state='online' WHERE id=$1`, busyInst2.ID)

	base := h.Now()
	dAuto := seedIdleDiskWithArch(t, h, prov.ID, tplAuto.ID, "d-auto-older", "linux/amd64", "us-central1-a", base.Add(-10*time.Minute))
	dOff := seedIdleDiskWithArch(t, h, prov.ID, tplOff.ID, "d-off-newer", "linux/amd64", "us-central1-b", base.Add(-1*time.Minute))
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	if got, _ := h.store.GetCacheDisk(ctx, dOff.ID); got.State != CacheDiskDeleted || got.DeletionReason != DiskDeletionAccountBudget {
		t.Fatalf("不可调度模板的较新盘 dOff 不得窃取 protectN，应被优先淘汰：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dAuto.ID); got.State != CacheDiskIdle {
		t.Fatalf("同池可调度盘 dAuto 应受 protectN 保护并保留：%+v", got)
	}
}

func TestController_ReclaimDisksDoesNotDoubleRetryFailedDeleteInOnePass(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-single-try", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-single-try", 3, 60, `{"zones":["us-central1-a"]}`)
	dBusy := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-busy-once-00000001", "us-central1-a", 60, testGCPDiskType, h.Now())
	if err := h.store.MarkCacheDiskDeleting(ctx, dBusy.ID, DiskDeletionManual); err != nil {
		t.Fatal(err)
	}
	h.fake.SetBusyDisks(dBusy.Name)

	before := h.fake.Counts().DeleteDisk
	mustReconcile(t, h)
	if delta := h.fake.Counts().DeleteDisk - before; delta != 1 {
		t.Fatalf("单轮 ReconcileOnce 中失败的 deleting 盘只应尝试云端 DeleteDisk 1 次，实际 %d 次", delta)
	}
}
