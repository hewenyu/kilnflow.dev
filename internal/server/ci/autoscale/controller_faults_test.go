package autoscale

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestController_MultiZoneStockoutFallbackAndCooldown(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-multi", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-fallback",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		Spot:           true,
		HourlyCostUSD:  0.20,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a","us-central1-b"]}`),
	})

	// 可用区 a 缺货时自动回退至可用区 b 成功创建。
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.fake.Created(); len(got) != 1 || got[0].Result.Zone != "us-central1-b" {
		t.Fatalf("应回退到 us-central1-b 创建实例，实际 %+v", got)
	}

	// 所有可用区均缺货时：实例记为 failed，记录失败统计并触发冷却期，冷却期内不再重复请求云端。
	h.fake.SetStockoutZones("us-central1-a", "us-central1-b")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil == nil || gotTpl.LastError == "" {
		t.Fatalf("全区缺货后模板应进入冷却期并记录 last_error：tpl=%+v err=%v", gotTpl, err)
	}
	countsAfterFail := h.fake.Counts().Create

	// 冷却期内再次协调，不应继续调用 CreateInstance。
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Create != countsAfterFail {
		t.Fatalf("冷却期内不应重试 CreateInstance：before=%d after=%d", countsAfterFail, h.fake.Counts().Create)
	}

	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 || usage[0].Launches != 1 || usage[0].Failures != 1 {
		t.Fatalf("全区缺货失败应计入月度失败统计：%+v err=%v", usage, err)
	}

	// 冷却期结束后恢复库存，再次协调应成功创建并清空冷却和错误。
	h.fake.SetStockoutZones()
	h.Advance(3 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 2 {
		t.Fatalf("冷却期满并恢复库存后应成功创建第 2 台实例，实际 %d", len(h.fake.Created()))
	}
	gotTpl, err = h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil != nil || gotTpl.LastError != "" {
		t.Fatalf("恢复创建成功后应清空冷却期与 last_error：%+v err=%v", gotTpl, err)
	}
}

func TestController_OrphanReconciliationAndGrace(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-orphan", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-orphan",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 活跃在册实例：不应被孤儿对账删除。
	tracked, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-tracked", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, tracked.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/vm-tracked"); err != nil {
		t.Fatal(err)
	}

	now := h.Now()
	h.fake.SeedInstances(
		cloud.RemoteInstance{Name: "vm-tracked", Zone: "us-central1-a", CreatedAt: now.Add(-10 * time.Minute)},
		cloud.RemoteInstance{Name: "vm-orphan-fresh", Zone: "us-central1-a", CreatedAt: now.Add(-30 * time.Second)},
		cloud.RemoteInstance{Name: "vm-orphan-stale", Zone: "us-central1-a", CreatedAt: now.Add(-5 * time.Minute)},
		cloud.RemoteInstance{
			Name:      "vm-other-cluster",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-10 * time.Minute),
			Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "other"},
		},
	)

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, inst := range h.fake.Instances() {
		remaining[inst.Name] = true
	}
	if remaining["vm-orphan-stale"] {
		t.Fatal("超过宽限期的孤儿 VM 应被清理")
	}
	for _, keep := range []string{"vm-tracked", "vm-orphan-fresh", "vm-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("实例 %s 不应被清理，当前存活 %+v", keep, remaining)
		}
	}

	// 推进时钟超过 OrphanInterval（5m）和 OrphanGrace（2m），通过 ReconcileOnce 周期对账清理先前的新生孤儿。
	h.Advance(6 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining = map[string]bool{}
	for _, inst := range h.fake.Instances() {
		remaining[inst.Name] = true
	}
	if remaining["vm-orphan-fresh"] {
		t.Fatal("宽限期过后周期对账应清理孤儿 VM vm-orphan-fresh")
	}
	if !remaining["vm-tracked"] || !remaining["vm-other-cluster"] {
		t.Fatalf("在册实例与其他集群实例应继续保留，当前 %+v", remaining)
	}
}

func TestController_WIFProviderOrphanReconciliation(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name:            "gcp-wif-orphan",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    5,
		Config:          json.RawMessage(`{"project_id":"wif-proj","auth_mode":"wif_oidc","cluster_tag":"wif-ci"}`),
		CredentialsHint: "wif:ctl@wif-proj.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif-orphan)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if prov.HasCredentials {
		t.Fatal("WIF 云账号 HasCredentials 应为 false")
	}

	h.fake.SeedInstance(cloud.RemoteInstance{
		Name:      "vm-wif-orphan",
		Zone:      "us-central1-a",
		CreatedAt: h.Now().Add(-5 * time.Minute),
		Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "wif-ci"},
	})

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatalf("WIF 孤儿对账失败：%v", err)
	}
	if got := h.fake.Instances(); len(got) != 0 {
		t.Fatalf("HasCredentials=false 的 WIF 云账号孤儿 VM 必须被清理，残留 %+v", got)
	}
}

func TestController_SingleConnectionPool(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)

	cfg := h.db.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	singleDB := store.New(pool)
	singleStore := NewStore(singleDB, testMasterKey(11))
	ctrl := NewController(ControllerConfig{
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
		DB:       singleDB,
		Store:    singleStore,
		Registry: cloud.NewRegistry(h.driver),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if err := singleStore.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := singleStore.CreateProvider(ctx, ProviderInput{
		Name: "gcp-single-conn", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"cluster_tag":"kiln"}`), Credentials: []byte(`{"type":"service_account"}`), CredentialsHint: "hint",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := singleStore.CreateTemplate(ctx, TemplateInput{
		ProviderID: prov.ID, Name: "linux-single", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 准备：1 台超时待回收实例 + 1 台云端孤儿 + 1 个排队待扩容 job，验证单连接池下 ReconcileOnce 不死锁。
	stale, _, _, err := singleStore.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-stale-single", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := singleDB.Exec(ctx, `UPDATE cloud_instances SET created_at = now() - interval '20 minutes' WHERE id=$1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{
		Name: "vm-orphan-single", Zone: "us-central1-a", CreatedAt: h.Now().Add(-10 * time.Minute),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.Advance(6 * time.Minute)

	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("MaxConns=1 下 ReconcileOnce 失败或死锁：%v", err)
	}
	if len(h.fake.Created()) != 1 {
		t.Fatalf("单连接池下应成功扩容 1 台实例，实际 %d", len(h.fake.Created()))
	}
	for _, rem := range h.fake.Instances() {
		if rem.Name == "vm-orphan-single" {
			t.Fatal("单连接池下孤儿实例应已被清理")
		}
	}
	gotStale, err := singleStore.GetInstance(ctx, stale.ID)
	if err != nil || gotStale.State != InstanceTerminated {
		t.Fatalf("单连接池下超时实例应已回收：%+v err=%v", gotStale, err)
	}
}

func TestController_ConsecutiveFailureBackoffAndTransientAdoption(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-backoff", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-backoff",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		Spot:           true,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	// 1. openProvider 失败必须写入冷却，避免每轮重试风暴。
	h.driver.SetFailOpen(errors.New("oidc unavailable"))
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) < 4*time.Minute {
		t.Fatalf("openProvider 失败应设置约 5m 冷却，实际 %+v err=%v", gotTpl, err)
	}
	h.driver.SetFailOpen(nil)
	h.Advance(6 * time.Minute)

	// 2. ErrAuth 连续失败指数退避（第 2 次 10m，第 3 次封顶 15m），冷却期内不发 CreateInstance。
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "permission denied"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) < 9*time.Minute {
		t.Fatalf("第 2 次连续失败应指数退避到 10m，实际 %v", gotTpl.CooldownUntil)
	}
	before := h.fake.Counts().Create
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Create != before {
		t.Fatalf("冷却期内不应重试 CreateInstance：before=%d after=%d", before, h.fake.Counts().Create)
	}

	h.Advance(11 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) != maxTemplateCooldown {
		t.Fatalf("连续失败冷却应封顶 %s，实际 %v（now=%s）", maxTemplateCooldown, gotTpl.CooldownUntil, h.Now())
	}

	// 3. 恢复后成功创建：清空退避与冷却。
	h.fake.SetFailCreate(nil)
	h.Advance(16 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil != nil || gotTpl.LastError != "" || len(h.fake.Created()) != 1 {
		t.Fatalf("成功后应清空冷却与错误：tpl=%+v created=%d", gotTpl, len(h.fake.Created()))
	}

	// 4. ErrTransient 响应丢失但远端 VM 已实际创建：通过 ListInstances 复查接管而非盲目重开。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "connection reset"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) != defaultTransientCooldown {
		t.Fatalf("成功重置后的首次 ErrTransient 应回落至 1m 退避，实际 %v", gotTpl.CooldownUntil)
	}
}

func TestController_TransientLostResponseAdoptsExistingRemote(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	adoptDrv := &lostResponseDriver{base: h.driver.Provider()}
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
		Registry: cloud.NewRegistry(adoptDrv),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-lost-resp", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-adopt",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		Spot:           true,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].State != InstanceBooting || active[0].Zone != "us-central1-a" {
		t.Fatalf("响应丢失但远端已创建时应复查并接管为 booting，实际 %+v err=%v", active, err)
	}
}

type lostResponseDriver struct {
	base *fakecloud.Provider
}

func (d *lostResponseDriver) Kind() cloud.Kind { return cloud.KindGCP }

func (d *lostResponseDriver) ValidateProviderConfig(_, _ []byte) (string, error) { return "hint", nil }
func (d *lostResponseDriver) ValidateTemplateConfig(_ []byte) error              { return nil }
func (d *lostResponseDriver) Open(_, _ []byte) (cloud.Provider, error)           { return d, nil }
func (d *lostResponseDriver) TestConnection(ctx context.Context) error {
	return d.base.TestConnection(ctx)
}

func (d *lostResponseDriver) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	return d.base.DeleteInstance(ctx, spec)
}

func (d *lostResponseDriver) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	return d.base.ListInstances(ctx, filter)
}

func (d *lostResponseDriver) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	_, err := d.base.CreateInstance(ctx, spec)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "response EOF after create"}
}

type hookCloudDriver struct {
	base       *fakecloud.Driver
	onOpen     func(cfgJSON []byte, base cloud.Provider) cloud.Provider
	openedCfgs []string
}

func (d *hookCloudDriver) Kind() cloud.Kind { return d.base.Kind() }
func (d *hookCloudDriver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	return d.base.ParseTemplateCacheConfig(cfgJSON)
}

func (d *hookCloudDriver) ValidateProviderConfig(cfg, creds []byte) (string, error) {
	return d.base.ValidateProviderConfig(cfg, creds)
}

func (d *hookCloudDriver) ValidateTemplateConfig(cfg []byte) error {
	return d.base.ValidateTemplateConfig(cfg)
}

func (d *hookCloudDriver) Open(cfg, creds []byte) (cloud.Provider, error) {
	p, err := d.base.Open(cfg, creds)
	if err != nil {
		return nil, err
	}
	d.openedCfgs = append(d.openedCfgs, string(cfg))
	if d.onOpen != nil {
		return d.onOpen(cfg, p), nil
	}
	return p, nil
}

type hookCloudProvider struct {
	cloud.Provider
	diskProv cloud.CacheDiskProvider
	onCreate func(context.Context, cloud.CreateSpec) (cloud.CreateResult, error)
	onDelete func(context.Context, cloud.DeleteSpec) error
}

func (p *hookCloudProvider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	if p.onCreate != nil {
		return p.onCreate(ctx, spec)
	}
	return p.Provider.CreateInstance(ctx, spec)
}

func (p *hookCloudProvider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	if p.onDelete != nil {
		return p.onDelete(ctx, spec)
	}
	return p.Provider.DeleteInstance(ctx, spec)
}

func (p *hookCloudProvider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	return p.diskProv.ListDisks(ctx, filter)
}

func (p *hookCloudProvider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	return p.diskProv.DeleteDisk(ctx, spec)
}

func TestController_MultiInstanceScaleActionNotHurtByCooldown(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-multi-count", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-multi", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 2 {
		t.Fatalf("act.Count=2 应在同一轮成功建出 2 台实例（首台 SetTemplateCooldown 不得触发假 ErrConfigChanged），实际 %d", got)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.ConfigRevision != 1 {
		t.Fatalf("SetTemplateCooldown 不应递增模板 config_revision：%+v err=%v", gotTpl, err)
	}
}

func TestController_ReconcilePassCacheInvalidatedOnProviderRevisionChange(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-pass-cache", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-old","cluster_tag":"tag-old"}`),
		Credentials:     []byte(`{"client_email":"sa@demo.iam.gserviceaccount.com"}`),
		CredentialsHint: "sa@demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-pass-cache", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	oldInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-old-before-edit", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, oldInst.ID, "us-central1-a", "fake://old"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, oldInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		createdProjects []string
		mutated         bool
	)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	baseDrv.Provider().SeedInstance(cloud.RemoteInstance{
		Name: oldInst.Name, Zone: "us-central1-a",
		Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "tag-old"},
	})
	hookDrv := &hookCloudDriver{
		base: baseDrv,
		onOpen: func(cfgJSON []byte, base cloud.Provider) cloud.Provider {
			var cfg struct {
				ProjectID string `json:"project_id"`
			}
			_ = json.Unmarshal(cfgJSON, &cfg)
			dp, _ := base.(cloud.CacheDiskProvider)
			return &hookCloudProvider{
				Provider: base,
				diskProv: dp,
				onDelete: func(ctx context.Context, spec cloud.DeleteSpec) error {
					if derr := base.DeleteInstance(ctx, spec); derr != nil {
						return derr
					}
					mu.Lock()
					doMutate := !mutated
					mutated = true
					mu.Unlock()
					if doMutate {
						_, _ = h.store.UpdateProviderGuarded(ctx, prov.ID, ProviderInput{
							Name: prov.Name, Kind: prov.Kind, Enabled: true, MaxInstances: 5,
							Config: json.RawMessage(`{"project_id":"proj-new","cluster_tag":"tag-new"}`),
						}, false)
					}
					return nil
				},
				onCreate: func(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
					mu.Lock()
					createdProjects = append(createdProjects, cfg.ProjectID)
					mu.Unlock()
					return base.CreateInstance(ctx, spec)
				},
			}
		},
	}
	h.ctrl.registry = cloud.NewRegistry(hookDrv)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)
	mu.Lock()
	defer mu.Unlock()
	if len(createdProjects) != 1 || createdProjects[0] != "proj-new" {
		t.Fatalf("同一 pass 中配置变更后 scaleUp 必须使用新版本客户端，实际创建目标项目=%v opened=%v", createdProjects, hookDrv.openedCfgs)
	}
	created := baseDrv.Provider().Created()
	if len(created) != 1 || created[0].Spec.ClusterTag != "tag-new" {
		t.Fatalf("新实例必须使用新 cluster_tag=tag-new，实际 %+v", created)
	}
}

type failingOrphanProvider struct {
	cloud.Provider
	diskProv      cloud.CacheDiskProvider
	failListInst  error
	failDelInst   error
	failListDisks error
	failDelDisk   error
}

func (p *failingOrphanProvider) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	if p.failListInst != nil {
		return nil, p.failListInst
	}
	return p.Provider.ListInstances(ctx, filter)
}

func (p *failingOrphanProvider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	if p.failDelInst != nil {
		return p.failDelInst
	}
	return p.Provider.DeleteInstance(ctx, spec)
}

func (p *failingOrphanProvider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	if p.failListDisks != nil {
		return nil, p.failListDisks
	}
	return p.diskProv.ListDisks(ctx, filter)
}

func (p *failingOrphanProvider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	if p.failDelDisk != nil {
		return p.failDelDisk
	}
	return p.diskProv.DeleteDisk(ctx, spec)
}

func TestController_OrphanReconciliationFailureDoesNotAdvanceSchedule(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	h.addProvider("gcp-orphan-err", true, 5)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	baseProv := baseDrv.Provider()
	old := h.Now().Add(-10 * time.Minute)
	baseProv.SeedInstance(cloud.RemoteInstance{
		Name: "vm-orphan-err", Zone: "us-central1-a", CreatedAt: old,
	})
	baseProv.SeedDisk(cloud.RemoteDisk{
		Name: "kiln-cache-orphan-err", Zone: "us-central1-a", CreatedAt: old,
	})

	fp := &failingOrphanProvider{Provider: baseProv, diskProv: baseProv}
	hookDrv := &hookCloudDriver{
		base: baseDrv,
		onOpen: func(_ []byte, _ cloud.Provider) cloud.Provider {
			return fp
		},
	}
	h.ctrl.registry = cloud.NewRegistry(hookDrv)

	h.Advance(6 * time.Minute)
	if !h.ctrl.orphanDue() {
		t.Fatal("推进时钟后应到达孤儿对账周期")
	}

	// 1. openProvider 失败：报错并进入账号级退避（1m），期间不会在 30s 或事件唤醒时立刻重扫。
	baseDrv.SetFailOpen(errors.New("open failed"))
	if err := h.ctrl.ReconcileOnce(ctx); err == nil {
		t.Fatal("openProvider 失败时 ReconcileOnce 应返回错误")
	}
	if h.ctrl.orphanDue() {
		t.Fatal("openProvider 失败后应进入账号级退避，不应立即再次到期")
	}
	h.Advance(30 * time.Second)
	if h.ctrl.orphanDue() {
		t.Fatal("仍在 1m 退避窗口内不应到期")
	}
	h.Advance(30 * time.Second)
	if !h.ctrl.orphanDue() {
		t.Fatal("达到 1m 退避窗口后应允许重试")
	}
	baseDrv.SetFailOpen(nil)

	// 2. DeleteInstance 与 DeleteDisk 同时失败：聚合两个错误并进入退避。
	fp.failDelInst = errors.New("delete instance boom")
	fp.failDelDisk = errors.New("delete disk boom")
	err := h.ctrl.ReconcileOrphansOnce(ctx)
	if err == nil || !errors.Is(err, fp.failDelInst) || !errors.Is(err, fp.failDelDisk) {
		t.Fatalf("应聚合实例和磁盘删除错误，实际 %v", err)
	}
	if h.ctrl.orphanDue() {
		t.Fatal("ReconcileOrphansOnce 失败后应进入账号级退避")
	}

	// 3. 退避到期后 ListInstances 失败：报错并继续指数退避（2m -> 4m）。
	h.Advance(2 * time.Minute)
	fp.failDelInst, fp.failDelDisk = nil, nil
	fp.failListInst = errors.New("list instances boom")
	if err := h.ctrl.ReconcileOnce(ctx); !errors.Is(err, fp.failListInst) {
		t.Fatalf("ListInstances 失败应返回原错误，实际 %v", err)
	}
	if h.ctrl.orphanDue() {
		t.Fatal("ListInstances 失败后应进入退避")
	}

	// 4. 退避到期且故障恢复后重试清理并推进至完整 OrphanInterval。
	h.Advance(4 * time.Minute)
	fp.failListInst = nil
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("恢复后 ReconcileOnce 失败：%v", err)
	}
	if h.ctrl.orphanDue() {
		t.Fatal("孤儿对账成功后应推进周期")
	}
	if len(baseProv.Instances()) != 0 || len(baseProv.Disks()) != 0 {
		t.Fatalf("孤儿实例与磁盘应全部清理：inst=%+v disks=%+v", baseProv.Instances(), baseProv.Disks())
	}
}

func TestController_OrphanReconciliationPerProviderBackoffAndDisabledSkip(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	_, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-broken", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"demo","cluster_tag":"broken"}`), Credentials: []byte(`{"k":"v"}`), CredentialsHint: "h",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-healthy", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"demo","cluster_tag":"healthy"}`), Credentials: []byte(`{"k":"v"}`), CredentialsHint: "h",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-disabled-broken", Kind: string(cloud.KindGCP), Enabled: false, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"demo","cluster_tag":"disabled-broken"}`), Credentials: []byte(`{"k":"v"}`), CredentialsHint: "h",
	})
	if err != nil {
		t.Fatal(err)
	}

	healthyProv := fakecloud.NewProvider(cloud.KindGCP)
	healthyProv.SetClusterTag("healthy")
	brokenProv := fakecloud.NewProvider(cloud.KindGCP)
	brokenProv.SetClusterTag("broken")
	brokenProv.SeedInstance(cloud.RemoteInstance{
		Name: "vm-broken-orphan", Zone: "us-central1-a", CreatedAt: h.Now().Add(-10 * time.Minute),
	})

	var (
		brokenFailOpen  atomic.Bool
		brokenOpenCalls atomic.Int32
	)
	brokenFailOpen.Store(true)
	drv := &multiProviderDriver{
		kind: cloud.KindGCP,
		open: func(cfgJSON []byte) (cloud.Provider, error) {
			var cfg struct {
				ClusterTag string `json:"cluster_tag"`
			}
			_ = json.Unmarshal(cfgJSON, &cfg)
			switch cfg.ClusterTag {
			case "broken":
				brokenOpenCalls.Add(1)
				if brokenFailOpen.Load() {
					return nil, errors.New("broken creds")
				}
				return brokenProv, nil
			case "disabled-broken":
				return nil, errors.New("disabled broken creds")
			default:
				return healthyProv, nil
			}
		},
	}
	h.ctrl.registry = cloud.NewRegistry(drv)

	h.Advance(6 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err == nil || !strings.Contains(err.Error(), "gcp-broken") || strings.Contains(err.Error(), "gcp-disabled-broken") {
		t.Fatalf("应仅报 gcp-broken 错误并静默跳过已停用空账号 gcp-disabled-broken，实际 %v", err)
	}
	if got := healthyProv.Counts().List; got != 1 {
		t.Fatalf("健康账号首轮应扫描 1 次，实际 %d", got)
	}
	if got := brokenOpenCalls.Load(); got != 1 {
		t.Fatalf("坏账号首轮应尝试打开 1 次，实际 %d", got)
	}

	h.Advance(30 * time.Second)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("退避窗口内 ReconcileOnce 不应触发孤儿扫描，实际 %v", err)
	}
	if healthyProv.Counts().List != 1 || brokenOpenCalls.Load() != 1 {
		t.Fatalf("退避窗口内不应重扫任何账号：healthy=%d broken=%d", healthyProv.Counts().List, brokenOpenCalls.Load())
	}

	// 推进到 1m 退避到期：仅重扫坏账号，健康账号绝对不能被重扫。
	h.Advance(35 * time.Second)
	if err := h.ctrl.ReconcileOnce(ctx); err == nil {
		t.Fatal("坏账号退避到期后重试仍应报错")
	}
	if got := healthyProv.Counts().List; got != 1 {
		t.Fatalf("坏账号重试期间健康账号不应被重扫，实际 healthy.List=%d", got)
	}
	if got := brokenOpenCalls.Load(); got != 2 {
		t.Fatalf("坏账号应完成第 2 次尝试并升级为 2m 退避，实际 %d", got)
	}

	// 2m 退避期间不重试；恢复坏账号并越过 2m 后仅重扫坏账号完成清理，健康账号仍维持 1 次。
	h.Advance(90 * time.Second)
	if h.ctrl.orphanDue() {
		t.Fatal("坏账号第 2 次失败后应退避 2m，90s 时不应到期")
	}
	brokenFailOpen.Store(false)
	h.Advance(35 * time.Second)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("坏账号恢复后重试应成功，实际 %v", err)
	}
	if got := healthyProv.Counts().List; got != 1 {
		t.Fatalf("坏账号恢复前健康账号仍未到 5m 周期，不应被重扫，实际 %d", got)
	}
	if len(brokenProv.Instances()) != 0 {
		t.Fatalf("坏账号恢复后孤儿实例应已清理：%+v", brokenProv.Instances())
	}
}

type multiProviderDriver struct {
	kind cloud.Kind
	open func(cfgJSON []byte) (cloud.Provider, error)
}

func (d *multiProviderDriver) Kind() cloud.Kind { return d.kind }

func (d *multiProviderDriver) ValidateProviderConfig(_, _ []byte) (string, error) { return "", nil }

func (d *multiProviderDriver) ValidateTemplateConfig(_ []byte) error { return nil }

func (d *multiProviderDriver) Open(cfgJSON, _ []byte) (cloud.Provider, error) { return d.open(cfgJSON) }

func TestController_FailCreatedInstanceReverseRacePreservesOnlineRunner(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-race", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-race", Pool: "default", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, HourlyCostUSD: 0.12, MaxInstances: 2,
		IdleTimeoutSeconds: 600, FirstIdleTimeoutSeconds: 300, MaxLifetimeSeconds: 3600,
		ProviderConfig: json.RawMessage(`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"]}`),
	})

	inst, rawToken, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-race-vm-1", Pool: tpl.Pool,
		RequestID: newUUIDv4(), Spot: true, CPU: tpl.CPU, HourlyCostUSD: tpl.HourlyCostUSD, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	sim := h.enrollSimulatedRunner(cloud.CreateSpec{
		Platform:    "linux/amd64",
		EnrollToken: rawToken,
		RunnerName:  inst.Name,
	}, 4, 8, 1)

	gotBefore, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || gotBefore.State != InstanceOnline || gotBefore.RunnerID == nil || *gotBefore.RunnerID != sim.id {
		t.Fatalf("Enroll 后实例应已进入 online 且绑定 Runner %d，实际 %+v err=%v", sim.id, gotBefore, err)
	}

	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	pass := &reconcilePass{c: h.ctrl, conn: conn, store: h.store.WithConn(conn)}
	lateErr := &cloud.CloudError{Kind: cloud.ErrTransient, Message: "wait zone operation timeout"}
	if cooledDown, err := pass.failCreatedInstance(ctx, *prov, *tpl, inst.ID, inst.Name, lateErr, nil); err != nil || cooledDown {
		t.Fatalf("实例已 online 时迟到的 failCreatedInstance 应静默返回 false, nil，实际 cooledDown=%v err=%v", cooledDown, err)
	}

	gotAfter, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || gotAfter.State != InstanceOnline || gotAfter.TerminatedAt != nil || gotAfter.LastError != "" {
		t.Fatalf("反向竞态后实例必须保持 online 且未写入失败态：%+v err=%v", gotAfter, err)
	}
	var (
		runnerState string
		runnerDrain bool
		archivedAt  *time.Time
	)
	if err := h.db.QueryRow(ctx, `SELECT r.state, r.drain, c.archived_at FROM runners r JOIN ci_runners c ON c.runner_id=r.id WHERE r.id=$1`, sim.id).
		Scan(&runnerState, &runnerDrain, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if runnerState != store.RunnerActive || runnerDrain || archivedAt != nil {
		t.Fatalf("活跃 Runner 不得被吊销或归档：state=%q drain=%v archived_at=%v", runnerState, runnerDrain, archivedAt)
	}
	refreshedTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || refreshedTpl.CooldownUntil != nil {
		t.Fatalf("忽略迟到建机失败后模板不应进入冷却期：%+v err=%v", refreshedTpl, err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 0 {
		t.Fatalf("忽略迟到建机失败后不应写入 $0 失败账单：%+v err=%v", usage, err)
	}
}
