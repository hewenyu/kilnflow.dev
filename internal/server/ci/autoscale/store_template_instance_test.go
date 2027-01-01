package autoscale

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestStoreTemplateCRUDAndControls(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}

	t1, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "win-spot-4c", ScaleMode: ScaleModeMissingOnly,
		Platforms: []string{"windows/amd64"}, Executors: []string{"host", "msvc"},
		CPU: 4, MemoryBytes: 16 * testGiB, Spot: true, HourlyCostUSD: 0.14, Priority: 50, MaxInstances: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if t1.Pool != store.DefaultPool || t1.IdleTimeoutSeconds != defaultIdleTimeoutSec || t1.FirstIdleTimeoutSeconds != defaultFirstIdleSec || t1.MaxLifetimeSeconds != defaultMaxLifetimeSec {
		t.Fatalf("默认值填充异常：%+v", t1)
	}

	t2, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "linux-auto-8c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "buildkit"},
		CPU: 8, MemoryBytes: 32 * testGiB, Spot: true, HourlyCostUSD: 0.22, Priority: 10, MaxInstances: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	list, err := s.ListTemplatesByProvider(ctx, p.ID)
	if err != nil || len(list) != 2 || list[0].ID != t2.ID || list[1].ID != t1.ID {
		t.Fatalf("应按 priority 升序返回：%v err=%v", list, err)
	}

	if err := s.SetTemplateScaleMode(ctx, t1.ID, ScaleModeOff); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Microsecond)
	if err := s.SetTemplateCooldown(ctx, t1.ID, &until, "ZONE_RESOURCE_POOL_EXHAUSTED"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTemplateByName(ctx, "win-spot-4c")
	if err != nil || got.ScaleMode != ScaleModeOff || got.CooldownUntil == nil || got.LastError != "ZONE_RESOURCE_POOL_EXHAUSTED" {
		t.Fatalf("更新状态后读取异常：%+v err=%v", got, err)
	}
	if err := s.SetTemplateCooldown(ctx, t1.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err = s.GetTemplate(ctx, t1.ID); err != nil || got.CooldownUntil != nil || got.LastError != "" {
		t.Fatalf("清除冷却后读取异常：%+v err=%v", got, err)
	}

	upd, err := s.UpdateTemplateGuarded(ctx, t1.ID, TemplateInput{
		ProviderID: p.ID, Name: "win-ondemand-4c", Pool: "win", ScaleMode: ScaleModeAuto,
		Platforms: []string{"windows/amd64"}, Executors: []string{"host", "msvc"},
		CPU: 4, MemoryBytes: 16 * testGiB, Spot: false, HourlyCostUSD: 0.32, Priority: 20, MaxInstances: 4, QueueGraceSeconds: 30,
	}, false)
	if err != nil || upd.Name != "win-ondemand-4c" || upd.Spot || upd.Pool != "win" || upd.QueueGraceSeconds != 30 {
		t.Fatalf("UpdateTemplateGuarded 异常：%+v err=%v", upd, err)
	}

	if err := s.DeleteTemplateGuarded(ctx, t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTemplate(ctx, t2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后应返回 ErrNotFound，实际 %v", err)
	}
}

func TestStoreTemplateFastIdleTimeout(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-fast-idle", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "bad-fast-idle",
		CPU: 2, MemoryBytes: 4 * testGiB, FastIdleTimeoutSeconds: -1,
	}); err == nil {
		t.Fatal("负数 FastIdleTimeoutSeconds 创建模板应失败")
	}

	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "linux-fast-idle",
		CPU: 4, MemoryBytes: 8 * testGiB, FastIdleTimeoutSeconds: 45,
	})
	if err != nil || tpl.FastIdleTimeoutSeconds != 45 {
		t.Fatalf("创建模板 FastIdleTimeoutSeconds 异常：tpl=%+v err=%v", tpl, err)
	}
	got, err := s.GetTemplate(ctx, tpl.ID)
	if err != nil || got.FastIdleTimeoutSeconds != 45 {
		t.Fatalf("读取模板 FastIdleTimeoutSeconds 异常：got=%+v err=%v", got, err)
	}

	upd, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: p.ID, Name: "linux-fast-idle",
		CPU: 4, MemoryBytes: 8 * testGiB, FastIdleTimeoutSeconds: 0,
	}, false)
	if err != nil || upd.FastIdleTimeoutSeconds != 0 {
		t.Fatalf("更新模板 FastIdleTimeoutSeconds=0 异常：upd=%+v err=%v", upd, err)
	}
	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: p.ID, Name: "linux-fast-idle",
		CPU: 4, MemoryBytes: 8 * testGiB, FastIdleTimeoutSeconds: -5,
	}, false); err == nil {
		t.Fatal("负数 FastIdleTimeoutSeconds 更新模板应失败")
	}
}

func TestStoreTemplateCacheDiskConfig(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-tpl-disk", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	base := TemplateInput{
		ProviderID: p.ID, Name: "tpl-disk", Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 2,
	}

	badZero := base
	badZero.CacheDiskEnabled = true
	badZero.CacheDiskSizeGB = 0
	if _, err := s.CreateTemplate(ctx, badZero); err == nil {
		t.Fatal("启用缓存盘且容量为 0 应拒绝")
	}

	badNeg := base
	badNeg.CacheDiskSizeGB = -10
	if _, err := s.CreateTemplate(ctx, badNeg); err == nil {
		t.Fatal("缓存盘容量为负数应拒绝")
	}

	enabled := base
	enabled.CacheDiskEnabled = true
	enabled.CacheDiskSizeGB = 120
	tpl, err := s.CreateTemplate(ctx, enabled)
	if err != nil || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != 120 {
		t.Fatalf("创建启用缓存盘模板异常：tpl=%+v err=%v", tpl, err)
	}

	// 关闭缓存盘时允许保留原容量或置 0。
	disabledKeep := base
	disabledKeep.CacheDiskEnabled = false
	disabledKeep.CacheDiskSizeGB = 120
	upd, err := s.UpdateTemplateGuarded(ctx, tpl.ID, disabledKeep, false)
	if err != nil || upd.CacheDiskEnabled || upd.CacheDiskSizeGB != 120 {
		t.Fatalf("关闭缓存盘保留容量异常：upd=%+v err=%v", upd, err)
	}

	disabledZero := base
	disabledZero.CacheDiskEnabled = false
	disabledZero.CacheDiskSizeGB = 0
	upd, err = s.UpdateTemplateGuarded(ctx, tpl.ID, disabledZero, false)
	if err != nil || upd.CacheDiskEnabled || upd.CacheDiskSizeGB != 0 {
		t.Fatalf("关闭缓存盘容量置 0 异常：upd=%+v err=%v", upd, err)
	}

	if _, err := s.UpdateTemplateGuarded(ctx, tpl.ID, badZero, false); err == nil {
		t.Fatal("UpdateTemplateGuarded 启用缓存盘且容量为 0 应拒绝")
	}
}

func TestStoreInstanceIntentAndToken(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst, tok, exp, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "kiln-eph-01", Pool: "default",
		RequestID: "req-uuid-1", Spot: true, HourlyCostUSD: 0.12, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if inst.State != InstanceCreating || tok == "" || !exp.After(time.Now()) {
		t.Fatalf("意图创建异常：inst=%+v tokLen=%d exp=%v", inst, len(tok), exp)
	}

	var (
		tokPool      string
		tokEphemeral bool
		tokSpot      bool
		tokBoundName string
		tokInstID    int64
	)
	if err := db.QueryRow(ctx, `SELECT pool, ephemeral, spot, bound_name, cloud_instance_id
		FROM enrollment_tokens WHERE token_hash=$1`, auth.HashEnrollToken(tok)).
		Scan(&tokPool, &tokEphemeral, &tokSpot, &tokBoundName, &tokInstID); err != nil {
		t.Fatalf("查询绑定注册令牌失败：%v", err)
	}
	if tokPool != "default" || !tokEphemeral || !tokSpot || tokBoundName != "kiln-eph-01" || tokInstID != inst.ID {
		t.Fatalf("令牌字段异常：pool=%q eph=%v spot=%v bound=%q instID=%d", tokPool, tokEphemeral, tokSpot, tokBoundName, tokInstID)
	}
}

func TestStoreInstanceLifecycle(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "kiln-eph-02", Spot: true, HourlyCostUSD: 0.12, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "projects/p/zones/us-central1-a/instances/kiln-eph-02"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceFailedAt(ctx, inst.ID, "create_failed", "late error", time.Now()); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("booting 实例不应被 MarkInstanceFailedAt 覆写为 failed，实际 err=%v", err)
	}
	var runnerID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key, last_seen_at) VALUES ('kiln-eph-02', '\x01', now()) RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE cloud_instances SET state='online', runner_id=$2, jobs_executed=2 WHERE id=$1`, inst.ID, runnerID); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []func() error{
		func() error { return s.DrainInstanceAndRunner(ctx, inst.ID, "idle_timeout") },
		func() error { return s.MarkInstanceDeleting(ctx, inst.ID, "idle_timeout") },
	} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}

	active, err := s.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].State != InstanceDeleting {
		t.Fatalf("ListActiveInstances 异常：%+v err=%v", active, err)
	}
	if _, err := s.FinalizeTerminatedInstance(ctx, inst.ID, "idle_timeout", time.Now()); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetInstanceByName(ctx, "kiln-eph-02")
	if err != nil || got.State != InstanceTerminated || got.JobsExecuted != 2 || got.TerminatedAt == nil || got.BootedAt == nil || got.RunnerID == nil || *got.RunnerID != runnerID {
		t.Fatalf("终态实例异常：%+v err=%v", got, err)
	}
	if err := s.MarkInstanceBooting(ctx, inst.ID, "z", "ref"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("终态不可回退为 booting，实际 err=%v", err)
	}
	if err := s.MarkInstanceFailedAt(ctx, inst.ID, "err", "boom", time.Now()); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("已 terminated 不可再转 failed，实际 err=%v", err)
	}
	if active, err = s.ListActiveInstances(ctx); err != nil || len(active) != 0 {
		t.Fatalf("终态实例不应出现在活跃列表中：%+v err=%v", active, err)
	}
	if recent, err := s.ListRecentInstances(ctx, 10); err != nil || len(recent) != 1 || recent[0].ID != inst.ID {
		t.Fatalf("ListRecentInstances 异常：%+v err=%v", recent, err)
	}
}

func TestStoreDrainCreatingInvalidatesTokenAndGuardedProviderUpdate(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "kiln-creating-drain", Spot: true, HourlyCostUSD: 0.12, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 有活跃实例时 UpdateProviderGuarded(forbidActive=true) 必须拦截；forbidActive=false 放行。
	_, err = s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"changed"}`),
	}, true)
	if !errors.Is(err, ErrActiveInstances) {
		t.Fatalf("有活跃实例时应返回 ErrActiveInstances，实际 %v", err)
	}
	if _, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 9,
	}, false); err != nil {
		t.Fatalf("forbidActive=false 更新失败：%v", err)
	}

	// creating 状态允许经 DrainInstanceAndRunner 终止，并同步作废未使用注册令牌。
	if err := s.DrainInstanceAndRunner(ctx, inst.ID, "manual"); err != nil {
		t.Fatalf("creating 状态应允许 DrainInstanceAndRunner，实际 %v", err)
	}
	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceDraining || got.TerminationReason != "manual" {
		t.Fatalf("DrainInstanceAndRunner 后状态异常：%+v err=%v", got, err)
	}
	var unused int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM enrollment_tokens WHERE cloud_instance_id=$1 AND used_at IS NULL`, inst.ID).Scan(&unused); err != nil || unused != 0 {
		t.Fatalf("creating 转 draining 应作废未用令牌，剩余 %d err=%v", unused, err)
	}

	if _, err := s.FinalizeTerminatedInstance(ctx, inst.ID, "manual", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"changed"}`),
	}, true); err != nil {
		t.Fatalf("无活跃实例后 UpdateProviderGuarded 应放行，实际 %v", err)
	}
}

func TestStoreConfigRevisionAndCreateIntentGuards(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateProviderAndTemplate(t, s)
	if p.ConfigRevision != 1 || tpl.ConfigRevision != 1 {
		t.Fatalf("初始 config_revision 应为 1：prov=%d tpl=%d", p.ConfigRevision, tpl.ConfigRevision)
	}

	// UpdateProviderHealth 与 SetTemplateCooldown 绝不递增 config_revision。
	if err := s.UpdateProviderHealth(ctx, p.ID, time.Now().UTC(), "warn"); err != nil {
		t.Fatal(err)
	}
	until := time.Now().UTC().Add(2 * time.Minute)
	if err := s.SetTemplateCooldown(ctx, tpl.ID, &until, "stockout"); err != nil {
		t.Fatal(err)
	}
	pAfterHealth, err := s.GetProvider(ctx, p.ID)
	if err != nil || pAfterHealth.ConfigRevision != 1 {
		t.Fatalf("UpdateProviderHealth 不应递增 config_revision：%+v err=%v", pAfterHealth, err)
	}
	tAfterCool, err := s.GetTemplate(ctx, tpl.ID)
	if err != nil || tAfterCool.ConfigRevision != 1 {
		t.Fatalf("SetTemplateCooldown 不应递增 config_revision：%+v err=%v", tAfterCool, err)
	}

	// 配置变更写操作递增 config_revision。
	if err := s.SetProviderEnabled(ctx, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateProviderCredentials(ctx, p.ID, []byte("new-creds"), "new-hint"); err != nil {
		t.Fatal(err)
	}
	pUpd, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 6,
		Config: json.RawMessage(`{"project_id":"demo-2"}`),
	}, false)
	if err != nil || pUpd.ConfigRevision != 4 {
		t.Fatalf("三次云账号配置写后 config_revision 应为 4：%+v err=%v", pUpd, err)
	}

	if err := s.SetTemplateScaleMode(ctx, tpl.ID, ScaleModeMissingOnly); err != nil {
		t.Fatal(err)
	}
	tUpd, err := s.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: p.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
		Spot: tpl.Spot, MaxInstances: 3,
	}, false)
	if err != nil || tUpd.ConfigRevision != 3 {
		t.Fatalf("两次模板配置写后 config_revision 应为 3：%+v err=%v", tUpd, err)
	}

	// 旧 revision 必须返回 ErrConfigChanged 且不留实例行/令牌。
	for _, tc := range []struct {
		name string
		in   CreateInstanceIntentInput
	}{
		{
			name: "旧 provider revision",
			in: CreateInstanceIntentInput{
				ProviderID: p.ID, TemplateID: tpl.ID,
				ExpectedProviderRevision: pUpd.ConfigRevision - 1, ExpectedTemplateRevision: tUpd.ConfigRevision,
				Name: "kiln-stale-prov", Spot: true, TriggerReason: TriggerMissing,
			},
		},
		{
			name: "旧 template revision",
			in: CreateInstanceIntentInput{
				ProviderID: p.ID, TemplateID: tpl.ID,
				ExpectedProviderRevision: pUpd.ConfigRevision, ExpectedTemplateRevision: tUpd.ConfigRevision - 1,
				Name: "kiln-stale-tpl", Spot: true, TriggerReason: TriggerMissing,
			},
		},
	} {
		if _, _, _, err := s.CreateInstanceIntent(ctx, tc.in); !errors.Is(err, ErrConfigChanged) {
			t.Fatalf("%s 应返回 ErrConfigChanged，实际 %v", tc.name, err)
		}
	}

	// 停用云账号或模板切换为 off 时，即使 expected revision 为 0 也拒绝建机意图。
	if err := s.SetProviderEnabled(ctx, p.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "kiln-disabled-prov", Spot: true, TriggerReason: TriggerMissing,
	}); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("云账号停用时应返回 ErrConfigChanged，实际 %v", err)
	}
	if err := s.SetProviderEnabled(ctx, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTemplateScaleMode(ctx, tpl.ID, ScaleModeOff); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "kiln-off-tpl", Spot: true, TriggerReason: TriggerMissing,
	}); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("模板 off 时应返回 ErrConfigChanged，实际 %v", err)
	}

	// 模板归属云账号不匹配时返回 ErrConfigChanged。
	p2, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-other-rev", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTemplateScaleMode(ctx, tpl.ID, ScaleModeAuto); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p2.ID, TemplateID: tpl.ID, Name: "kiln-wrong-prov", Spot: true, TriggerReason: TriggerMissing,
	}); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("模板归属账号不匹配时应返回 ErrConfigChanged，实际 %v", err)
	}

	var instCount, tokCount int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM cloud_instances`).Scan(&instCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM enrollment_tokens`).Scan(&tokCount); err != nil {
		t.Fatal(err)
	}
	if instCount != 0 || tokCount != 0 {
		t.Fatalf("被拒意图不应残留任何记录：inst=%d tok=%d", instCount, tokCount)
	}
}

func TestStoreCreateInstanceIntentConcurrentWithUpdateProviderGuarded(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	for round := range 8 {
		p, err := s.CreateProvider(ctx, ProviderInput{
			Name: fmt.Sprintf("gcp-race-%d", round), Kind: "gcp", Enabled: true, MaxInstances: 5,
			Config: json.RawMessage(`{"project_id":"proj-old"}`), Credentials: []byte("creds"),
		})
		if err != nil {
			t.Fatal(err)
		}
		tpl, err := s.CreateTemplate(ctx, TemplateInput{
			ProviderID: p.ID, Name: fmt.Sprintf("tpl-race-%d", round), ScaleMode: ScaleModeAuto,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
			CPU: 4, MemoryBytes: 8 * testGiB, Spot: true, MaxInstances: 5,
		})
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var (
			wg        sync.WaitGroup
			intentErr error
			updateErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, _, intentErr = s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
				ProviderID:               p.ID,
				TemplateID:               tpl.ID,
				ExpectedProviderRevision: p.ConfigRevision,
				ExpectedTemplateRevision: tpl.ConfigRevision,
				Name:                     fmt.Sprintf("kiln-race-%d", round),
				Spot:                     true,
				TriggerReason:            TriggerMissing,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, updateErr = s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
				Name: p.Name, Kind: p.Kind, Enabled: true, MaxInstances: 5,
				Config: json.RawMessage(`{"project_id":"proj-new"}`),
			}, true)
		}()
		close(start)
		wg.Wait()

		switch {
		case intentErr == nil && updateErr == nil:
			t.Fatalf("round %d: CreateInstanceIntent 与 UpdateProviderGuarded(forbidActive=true) 绝不可同时成功", round)
		case intentErr == nil:
			if _, ok := errors.AsType[*ActiveInstancesError](updateErr); !ok {
				t.Fatalf("round %d: 意图先提交时更新应返回 ActiveInstancesError，实际 %v", round, updateErr)
			}
		case updateErr == nil:
			if !errors.Is(intentErr, ErrConfigChanged) {
				t.Fatalf("round %d: 更新先提交时意图应返回 ErrConfigChanged，实际 %v", round, intentErr)
			}
		default:
			t.Fatalf("round %d: 两者不应同时失败：intentErr=%v updateErr=%v", round, intentErr, updateErr)
		}
	}
}
