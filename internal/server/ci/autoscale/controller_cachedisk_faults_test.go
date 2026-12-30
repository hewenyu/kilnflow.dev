package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

type transientCreateMode int

const (
	transientNormal transientCreateMode = iota
	transientLostBothVMAndDisk
	transientLostOnlyDiskCreated
	transientNothingCreated
)

type cacheDiskFaultDriver struct {
	driver *fakecloud.Driver
	base   *fakecloud.Provider
	mu     sync.Mutex
	mode   transientCreateMode
}

func (d *cacheDiskFaultDriver) setMode(m transientCreateMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mode = m
}

func (d *cacheDiskFaultDriver) Kind() cloud.Kind { return cloud.KindGCP }
func (d *cacheDiskFaultDriver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	return d.driver.ParseTemplateCacheConfig(cfgJSON)
}

func (d *cacheDiskFaultDriver) ValidateProviderConfig(_, _ []byte) (string, error) {
	return "hint", nil
}
func (d *cacheDiskFaultDriver) ValidateTemplateConfig(_ []byte) error    { return nil }
func (d *cacheDiskFaultDriver) Open(_, _ []byte) (cloud.Provider, error) { return d, nil }
func (d *cacheDiskFaultDriver) TestConnection(ctx context.Context) error {
	return d.base.TestConnection(ctx)
}

func (d *cacheDiskFaultDriver) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	d.mu.Lock()
	mode := d.mode
	d.mu.Unlock()

	switch mode {
	case transientLostBothVMAndDisk:
		if _, err := d.base.CreateInstance(ctx, spec); err != nil {
			return cloud.CreateResult{}, err
		}
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "response EOF after VM+disk create"}
	case transientLostOnlyDiskCreated:
		if spec.CacheDisk != nil {
			zone := "us-central1-a"
			if len(spec.CandidateZones) > 0 {
				zone = spec.CandidateZones[0]
			}
			d.base.SeedDisk(cloud.RemoteDisk{
				Name: spec.CacheDisk.Name,
				Zone: zone,
			})
		}
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "timeout after partial disk creation"}
	case transientNothingCreated:
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "network timeout before create"}
	default:
		return d.base.CreateInstance(ctx, spec)
	}
}

func (d *cacheDiskFaultDriver) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	return d.base.DeleteInstance(ctx, spec)
}

func (d *cacheDiskFaultDriver) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	return d.base.ListInstances(ctx, filter)
}

func (d *cacheDiskFaultDriver) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	return d.base.DeleteDisk(ctx, spec)
}

func (d *cacheDiskFaultDriver) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	return d.base.ListDisks(ctx, filter)
}

var (
	_ cloud.Provider          = (*cacheDiskFaultDriver)(nil)
	_ cloud.CacheDiskProvider = (*cacheDiskFaultDriver)(nil)
)

func newFaultControllerHarness(t *testing.T) (*controllerHarness, *cacheDiskFaultDriver) {
	t.Helper()
	h := newControllerHarness(t)
	faultDrv := &cacheDiskFaultDriver{driver: h.driver, base: h.fake}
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
		Registry: cloud.NewRegistry(faultDrv),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})
	return h, faultDrv
}

func TestController_CacheDiskTransientAdoptionAndPartialCreate(t *testing.T) {
	t.Parallel()
	h, faultDrv := newFaultControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-transient-disk", true, 10)
	h.addCacheDiskTemplate(prov.ID, "linux-transient", 5, 60, `{"zones":["us-central1-a"]}`)

	// 场景 1：CreateInstance 瞬态超时但云端已建出 VM 与盘 -> 反查认领 VM 并经 ListDisks 补全盘引用确认 attached。
	faultDrv.setMode(transientLostBothVMAndDisk)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].State != InstanceBooting || active[0].Zone != "us-central1-a" || active[0].CacheDiskID == nil {
		t.Fatalf("应认领远端已建出的 VM：%+v err=%v", active, err)
	}
	adoptedDisk, err := h.store.GetCacheDisk(ctx, *active[0].CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, adoptedDisk, active[0].ID, "us-central1-a", testGCPDiskType)

	// 场景 2：CreateInstance 瞬态超时且仅建出云盘（无 VM）-> DetachCacheDiskForDeleting -> 下轮删云盘进入 deleted。
	faultDrv.setMode(transientLostOnlyDiskCreated)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	deletingDisks, err := h.store.ListDeletingCacheDisks(ctx)
	if err != nil || len(deletingDisks) != 1 || deletingDisks[0].Zone != "us-central1-a" || deletingDisks[0].ProviderRef == "" {
		t.Fatalf("仅建出盘的瞬态超时应转为 deleting 并补全引用：%+v err=%v", deletingDisks, err)
	}
	partialDiskID := deletingDisks[0].ID

	// 场景 3：CreateInstance 瞬态超时且云端无 VM 也无盘 -> MarkCacheDiskFailed（failed 终态）。
	faultDrv.setMode(transientNothingCreated)
	h.Advance(2 * time.Minute)
	mustReconcile(t, h)
	if got, _ := h.store.GetCacheDisk(ctx, partialDiskID); got.State != CacheDiskDeleted {
		t.Fatalf("partialDisk 应在下轮 reclaimDisks 被删除为 deleted：%+v", got)
	}
	allDisks, err := h.store.ListCacheDisks(ctx, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(allDisks, func(d CloudCacheDisk) bool { return d.State == CacheDiskFailed && d.DeletedAt != nil }) {
		t.Fatalf("云端无盘的瞬态失败应记为 failed 终态：%+v", allDisks)
	}
}

func TestController_CacheDiskCrashRecoveryReclaim(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-crash-rec", true, 10)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-crash", 5, 60, `{"zones":["us-central1-a"]}`)

	// 1. 进程在 CreateInstance 后、写库前崩溃（inst.Zone=="" 且盘为 creating），超时回收必须反查删 VM 与删盘。
	crashInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-crashed-before-db", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	crashDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: crashInst.ID,
		Name: "kiln-cache-crashed-00000001", SizeGB: 60, DiskType: testGCPDiskType,
	})
	if err != nil {
		t.Fatal(err)
	}
	crashVMRef := "fake://gcp/zones/us-central1-a/instances/vm-crashed-before-db"
	h.fake.SeedInstance(cloud.RemoteInstance{Name: crashInst.Name, Zone: "us-central1-a", ProviderRef: crashVMRef})
	h.fake.SeedDisk(cloud.RemoteDisk{Name: crashDisk.Name, Zone: "us-central1-a", Users: []string{crashVMRef}})
	h.exec(`UPDATE cloud_instances SET created_at = $2 WHERE id=$1`, crashInst.ID, h.Now().Add(-15*time.Minute))

	// 2. 两块挂在已终态实例上的孤立 creating 盘：一块云端存在（转 deleting -> deleted），一块云端不存在（转 failed）。
	seedOrphanCreating := func(vmName, diskName string, seedRemote bool) *CloudCacheDisk {
		t.Helper()
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: vmName, Spot: true, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.MarkInstanceFailedAt(ctx, inst.ID, reasonCreateFailed, "crash", h.Now()); err != nil {
			t.Fatal(err)
		}
		d, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
			Name: diskName, SizeGB: 60, DiskType: testGCPDiskType,
		})
		if err != nil {
			t.Fatal(err)
		}
		if seedRemote {
			h.fake.SeedDisk(cloud.RemoteDisk{Name: diskName, Zone: "us-central1-a"})
		}
		return d
	}
	orphanExists := seedOrphanCreating("vm-term-orphan-exists", "kiln-cache-orphan-creating-1", true)
	orphanMissing := seedOrphanCreating("vm-term-orphan-missing", "kiln-cache-orphan-creating-2", false)

	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("无 zone 的崩溃实例必须经反查删除，残留 %+v", h.fake.Instances())
	}
	if got, _ := h.store.GetInstance(ctx, crashInst.ID); got.State != InstanceTerminated || got.Zone != "us-central1-a" {
		t.Fatalf("崩溃实例应补全 zone 并终结：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, crashDisk.ID); got.State != CacheDiskDeleted {
		t.Fatalf("崩溃实例的 creating 盘在云端存在，应在同轮删为 deleted：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, orphanExists.ID); got.State != CacheDiskDeleted {
		t.Fatalf("已终态实例的云端存在孤立 creating 盘应删为 deleted：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, orphanMissing.ID); got.State != CacheDiskFailed || got.DeletedAt == nil {
		t.Fatalf("已终态实例的云端不存在孤立 creating 盘应标为 failed：%+v", got)
	}
}

type multiProjectFakeDriver struct {
	providers map[string]*fakecloud.Provider
}

func (d *multiProjectFakeDriver) Kind() cloud.Kind { return cloud.KindGCP }
func (d *multiProjectFakeDriver) ValidateProviderConfig(_, _ []byte) (string, error) {
	return "hint", nil
}
func (d *multiProjectFakeDriver) ValidateTemplateConfig(_ []byte) error { return nil }

func (d *multiProjectFakeDriver) Open(cfgJSON, _ []byte) (cloud.Provider, error) {
	var cfg struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return nil, err
	}
	p, ok := d.providers[cfg.ProjectID]
	if !ok {
		return nil, fmt.Errorf("unknown project %q", cfg.ProjectID)
	}
	return p, nil
}

func TestController_CacheDiskCrossProviderMigrationReclaimsOnOldProvider(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	fakeP1 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP1.SetClusterTag("cluster-p1")
	fakeP1.SetNow(h.Now)
	fakeP2 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP2.SetClusterTag("cluster-p2")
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
		Registry: cloud.NewRegistry(&multiProjectFakeDriver{providers: map[string]*fakecloud.Provider{"proj-a": fakeP1, "proj-b": fakeP2}}),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov1, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-proj-a", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-a","cluster_tag":"cluster-p1"}`),
		Credentials:     []byte(`{"client_email":"a@proj-a.iam.gserviceaccount.com"}`),
		CredentialsHint: "a@proj-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	prov2, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-proj-b", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-b","cluster_tag":"cluster-p2"}`),
		Credentials:     []byte(`{"client_email":"b@proj-b.iam.gserviceaccount.com"}`),
		CredentialsHint: "b@proj-b",
	})
	if err != nil {
		t.Fatal(err)
	}

	tpl := h.addCacheDiskTemplate(prov1.ID, "linux-migrate", 4, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)

	// 在旧账号 prov1 下预置：1 块 idle 盘 + 1 台 draining 实例及其 attached 盘。
	idleRef := "fake://gcp/zones/us-central1-a/disks/kiln-cache-p1-idle"
	fakeP1.SeedDisk(cloud.RemoteDisk{Name: "kiln-cache-p1-idle", Zone: "us-central1-a", ProviderRef: idleRef, CreatedAt: h.Now()})
	var idleDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, last_used_at
	) VALUES ($1,$2,'kiln-cache-p1-idle','us-central1-a',$3,60,'pd-balanced','idle',$4) RETURNING id`,
		prov1.ID, tpl.ID, idleRef, h.Now()).Scan(&idleDiskID); err != nil {
		t.Fatal(err)
	}

	oldInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov1.ID, TemplateID: tpl.ID, Name: "vm-p1-old", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldVMRef := "fake://gcp/zones/us-central1-a/instances/vm-p1-old"
	fakeP1.SeedInstance(cloud.RemoteInstance{Name: "vm-p1-old", Zone: "us-central1-a", ProviderRef: oldVMRef})
	if err := h.store.MarkInstanceBooting(ctx, oldInst.ID, "us-central1-a", oldVMRef); err != nil {
		t.Fatal(err)
	}
	attDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov1.ID, TemplateID: tpl.ID, InstanceID: oldInst.ID,
		Name: "kiln-cache-p1-att", SizeGB: 60, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	attRef := "fake://gcp/zones/us-central1-a/disks/kiln-cache-p1-att"
	fakeP1.SeedDisk(cloud.RemoteDisk{Name: attDisk.Name, Zone: "us-central1-a", ProviderRef: attRef, Users: []string{oldVMRef}})
	if err := h.store.ConfirmCacheDiskAttached(ctx, attDisk.ID, "us-central1-a", attRef); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, oldInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}

	// 将模板归属切换到新账号 prov2（模拟历史或异常跨账号迁移），并入队 1 个待扩容任务。
	if _, err := h.store.updateTemplateOn(ctx, h.db, tpl.ID, TemplateInput{
		ProviderID: prov2.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
		MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	// 旧账号的 idle 盘与刚解绑盘均应经旧账号 prov1 删除进入 deleted，新账号 prov2 不得收到删盘或跨账号复用请求。
	for _, id := range []int64{idleDiskID, attDisk.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskDeleted {
			t.Fatalf("旧账号盘 %d 应在同轮转为 deleted：%+v err=%v", id, got, err)
		}
	}
	if len(fakeP1.Disks()) != 0 || len(fakeP1.Instances()) != 0 {
		t.Fatalf("旧账号 prov1 的 VM 与两块旧盘均应被清理：insts=%+v disks=%+v", fakeP1.Instances(), fakeP1.Disks())
	}
	if len(fakeP1.DeletedDisks()) != 2 || len(fakeP2.DeletedDisks()) != 0 {
		t.Fatalf("删盘必须走旧账号 prov1 且不触碰 prov2：p1=%+v p2=%+v", fakeP1.DeletedDisks(), fakeP2.DeletedDisks())
	}
	createdP2 := fakeP2.Created()
	if len(createdP2) != 1 || createdP2[0].Spec.CacheDisk == nil || createdP2[0].Spec.CacheDisk.ProviderRef != "" {
		t.Fatalf("新账号 prov2 应原子新建专属缓存盘，绝不跨账号挂载旧盘：%+v", createdP2)
	}
	newInst, err := h.store.GetInstanceByName(ctx, createdP2[0].Spec.Name)
	if err != nil || newInst.ProviderID != prov2.ID || newInst.CacheDiskID == nil {
		t.Fatalf("新实例应归属 prov2 并绑定新盘：%+v err=%v", newInst, err)
	}
	newDisk, err := h.store.GetCacheDisk(ctx, *newInst.CacheDiskID)
	if err != nil || newDisk.ProviderID != prov2.ID || newDisk.State != CacheDiskAttached {
		t.Fatalf("新缓存盘应归属 prov2 且为 attached：%+v err=%v", newDisk, err)
	}
}

func TestController_ConfirmPendingCacheDisksAfterTransientAdoption(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-f15", true, 5)
	_ = h.addCacheDiskTemplate(prov.ID, "linux-f15", 5, 80, `{"zones":["us-central1-a"]}`)

	var (
		mu          sync.Mutex
		injectOnce  = true
		seenSizesGB []int64
	)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	fp := baseDrv.Provider()
	fp.SetNow(h.Now)
	hookDrv := &hookCloudDriver{
		base: baseDrv,
		onOpen: func(_ []byte, base cloud.Provider) cloud.Provider {
			dp, _ := base.(cloud.CacheDiskProvider)
			return &hookCloudProvider{
				Provider: base,
				diskProv: dp,
				onCreate: func(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
					if spec.CacheDisk != nil {
						mu.Lock()
						seenSizesGB = append(seenSizesGB, spec.CacheDisk.SizeGB)
						mu.Unlock()
					}
					res, err := base.CreateInstance(ctx, spec)
					if err != nil {
						return res, err
					}
					mu.Lock()
					shouldInject := injectOnce
					injectOnce = false
					mu.Unlock()
					if shouldInject {
						fp.SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "disks api timeout"})
						return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "create timeout"}
					}
					return res, nil
				},
			}
		},
	}
	h.ctrl.registry = cloud.NewRegistry(hookDrv)

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created := fp.Created()
	if len(created) != 1 {
		t.Fatalf("期望创建 1 台实例，实际 %d", len(created))
	}
	inst1, err := h.store.GetInstanceByName(ctx, created[0].Spec.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil {
		t.Fatalf("收养后实例应为 booting 且绑定缓存盘：%+v err=%v", inst1, err)
	}
	disk1, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil || disk1.State != CacheDiskCreating {
		t.Fatalf("ListDisks 失败时缓存盘应暂留 creating：%+v err=%v", disk1, err)
	}

	runner := h.enrollSimulatedRunner(created[0].Spec, 4, 8, 1)
	jobs := runner.acquire()
	if len(jobs) != 1 {
		t.Fatalf("期望领取 1 个任务，实际 %d", len(jobs))
	}
	runner.completeSuccess(jobs[0].Ref)
	runner.retire("idle")

	fp.SetFailListDisks(nil)
	mustReconcile(t, h)

	diskAfterRetire, err := h.store.GetCacheDisk(ctx, disk1.ID)
	if err != nil || diskAfterRetire.State != CacheDiskIdle || diskAfterRetire.ProviderRef == "" {
		t.Fatalf("健康盘补确认后随实例退役应转入 idle 而非销毁：%+v err=%v", diskAfterRetire, err)
	}
	if len(fp.DeletedDisks()) != 0 {
		t.Fatalf("健康缓存盘不应被销毁，实际删除列表=%+v", fp.DeletedDisks())
	}

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created = fp.Created()
	if len(created) != 2 || created[1].Spec.CacheDisk == nil || created[1].Spec.CacheDisk.Name != disk1.Name {
		t.Fatalf("第 2 台实例应复用已恢复的健康缓存盘 %s，实际 %+v", disk1.Name, created)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seenSizesGB, []int64{80, 80}) {
		t.Fatalf("建盘与复用两条路径均须透传精确 SizeGB=80，实际 %v", seenSizesGB)
	}
}

func TestController_NonGCPCustomCloudDriverCacheDiskEndToEnd(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	h.exec(`ALTER TABLE cloud_providers DROP CONSTRAINT cloud_providers_kind_check`)

	awsKind := cloud.Kind("aws")
	awsDrv := fakecloud.NewDriver(awsKind)
	awsDrv.DefaultDiskType = "gp3"
	awsProv := awsDrv.Provider()
	awsProv.SetNow(h.Now)
	h.ctrl.registry = cloud.NewRegistry(h.driver, awsDrv)

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name:            "aws-prod",
		Kind:            string(awsKind),
		Enabled:         true,
		MaxInstances:    5,
		Config:          json.RawMessage(`{"cluster_tag":"kiln-aws"}`),
		Credentials:     []byte(`{"role_arn":"arn:aws:iam::123456789012:role/kiln"}`),
		CredentialsHint: "arn:aws:iam::123456789012:role/kiln",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addCacheDiskTemplate(prov.ID, "aws-linux-cache", 3, 80, `{"zones":["us-east-1a"]}`)

	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created := awsProv.Created()
	if len(created) != 1 {
		t.Fatalf("AWS 驱动应创建 1 台实例，实际 %d", len(created))
	}
	spec1 := created[0].Spec
	assertNewCacheDiskSpec(t, spec1.CacheDisk, 80, "gp3")

	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil {
		t.Fatalf("AWS 首次扩容实例状态异常：%+v err=%v", inst1, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, disk, inst1.ID, "us-east-1a", "gp3")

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
	if diskAfter1.DiskType != "gp3" {
		t.Fatalf("AWS 解绑后空闲盘类型应保持 gp3：%+v", diskAfter1)
	}

	job2 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created = awsProv.Created()
	if len(created) != 2 {
		t.Fatalf("AWS 驱动应创建第 2 台实例，实际 %d", len(created))
	}
	assertReuseCacheDiskSpec(t, created[1].Spec, diskAfter1)

	sr2 := h.enrollSimulatedRunner(created[1].Spec, 4, 8, 1)
	jobs2 := sr2.acquire()
	if len(jobs2) != 1 || jobs2[0].JobId != job2 {
		t.Fatalf("应领取 job2=%d，实际 %+v", job2, jobs2)
	}
	sr2.completeSuccess(jobs2[0].Ref)
	sr2.retire("idle")
	h.Advance(10 * time.Minute)
	mustReconcile(t, h)

	if _, err := h.store.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: prov.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
		MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		CacheDiskEnabled: true, CacheDiskSizeGB: 80,
		ProviderConfig: json.RawMessage(`{"cache_disk_type":"io2","zones":["us-east-1a"]}`),
	}, false); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	diskFinal, err := h.store.GetCacheDisk(ctx, disk.ID)
	if err != nil || diskFinal.State != CacheDiskDeleted {
		t.Fatalf("模板切换为 io2 后旧 gp3 缓存盘应被回收为 deleted：%+v err=%v", diskFinal, err)
	}
	if len(awsProv.DeletedDisks()) != 1 || awsProv.DeletedDisks()[0].Name != disk.Name {
		t.Fatalf("AWS 驱动应删除旧 gp3 缓存盘，实际 %+v", awsProv.DeletedDisks())
	}
}
