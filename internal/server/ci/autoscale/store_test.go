package autoscale

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/retention"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

var _ retention.Purger = (*Store)(nil)

func TestMain(m *testing.M) { pgtest.Main(m) }

func testMasterKey(seed byte) []byte {
	k := make([]byte, secretbox.KeySize)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func newTestStore(t *testing.T) (*Store, *store.DB) {
	t.Helper()
	db := store.New(pgtest.Pool(t))
	return NewStore(db, testMasterKey(1)), db
}

func mustCreateProviderAndTemplate(t *testing.T, s *Store) (*CloudProvider, *CloudTemplate) {
	t.Helper()
	ctx := t.Context()
	p, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 5, Credentials: []byte("creds"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := s.CreateTemplate(ctx, TemplateInput{
		ProviderID: p.ID, Name: "linux-4c", Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 2, Spot: true, HourlyCostUSD: 0.36, MaxInstances: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, tpl
}

func TestStoreGlobalEnabled(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	enabled, err := s.GlobalEnabled(ctx)
	if err != nil || enabled {
		t.Fatalf("默认开关应为 false，实际 enabled=%v err=%v", enabled, err)
	}
	if err := s.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if enabled, err = s.GlobalEnabled(ctx); err != nil || !enabled {
		t.Fatalf("开启后应为 true，实际 enabled=%v err=%v", enabled, err)
	}
	if err := s.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if enabled, err = s.GlobalEnabled(ctx); err != nil || enabled {
		t.Fatalf("关闭后应为 false，实际 enabled=%v err=%v", enabled, err)
	}
}

func TestStoreProviderCredentialsEnvelope(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	if _, err := s.CreateProvider(ctx, ProviderInput{Name: "empty-creds", Kind: "gcp", Enabled: true, MaxInstances: 2}); err == nil {
		t.Fatal("创建云账号时凭据为空应失败")
	}

	creds1 := []byte(`{"client_email":"sa@proj.iam.gserviceaccount.com","private_key":"secret-1"}`)
	p1, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-prod", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"demo"}`), Credentials: creds1, CredentialsHint: "sa@proj (key:12345678)",
	})
	if err != nil {
		t.Fatal(err)
	}

	var rawCT, rawDEK []byte
	if err := db.QueryRow(ctx, `SELECT credentials_ct, credentials_dek FROM cloud_providers WHERE id=$1`, p1.ID).Scan(&rawCT, &rawDEK); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawCT, []byte("secret-1")) || len(rawDEK) == 0 {
		t.Fatal("数据库中凭据应已加密")
	}

	plain, err := s.DecryptProviderCredentials(ctx, p1.ID)
	if err != nil || !bytes.Equal(plain, creds1) {
		t.Fatalf("解密凭据失败：plain=%q err=%v", plain, err)
	}
	if _, err := NewStore(db, testMasterKey(99)).DecryptProviderCredentials(ctx, p1.ID); err == nil {
		t.Fatal("错误主密钥不应解密成功")
	}

	p2, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-other", Kind: "gcp", Enabled: true, MaxInstances: 3,
		Credentials: []byte(`{"k":"v2"}`), CredentialsHint: "hint2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE cloud_providers SET credentials_ct=$2, credentials_dek=$3 WHERE id=$1`, p2.ID, rawCT, rawDEK); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecryptProviderCredentials(ctx, p2.ID); err == nil {
		t.Fatal("挪用到其他 provider ID 的密文应因 AAD 不匹配而解密失败")
	}

	credsNew := []byte(`{"private_key":"secret-rotated"}`)
	if err := s.UpdateProviderCredentials(ctx, p1.ID, credsNew, "sa@proj (key:87654321)"); err != nil {
		t.Fatal(err)
	}
	if plain, err = s.DecryptProviderCredentials(ctx, p1.ID); err != nil || !bytes.Equal(plain, credsNew) {
		t.Fatalf("轮换后解密异常：plain=%q err=%v", plain, err)
	}
}

func TestStoreProviderCRUD(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	creds1 := []byte(`{"key":"keep-me"}`)
	p1, err := s.CreateProvider(ctx, ProviderInput{
		Name: "gcp-prod", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"project_id":"demo"}`), Credentials: creds1, CredentialsHint: "hint-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p1.HasCredentials || p1.CredentialsHint != "hint-1" || !p1.Enabled {
		t.Fatalf("创建结果异常：%+v", p1)
	}

	updated, err := s.UpdateProviderGuarded(ctx, p1.ID, ProviderInput{
		Name: "gcp-prod-renamed", Kind: "gcp", Enabled: false, MaxInstances: 8,
		Config: json.RawMessage(`{"project_id":"demo-2"}`),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "gcp-prod-renamed" || updated.Enabled || updated.MaxInstances != 8 || updated.CredentialsHint != "hint-1" {
		t.Fatalf("空凭据更新后结果异常：%+v", updated)
	}
	if plain, err := s.DecryptProviderCredentials(ctx, p1.ID); err != nil || !bytes.Equal(plain, creds1) {
		t.Fatalf("空凭据更新不应破坏原有凭据：plain=%q err=%v", plain, err)
	}

	if err := s.SetProviderEnabled(ctx, p1.ID, true); err != nil {
		t.Fatal(err)
	}
	checked := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.UpdateProviderHealth(ctx, p1.ID, checked, "配额告警"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetProviderByName(ctx, "gcp-prod-renamed")
	if err != nil || !got.Enabled || got.LastError != "配额告警" || got.LastCheckedAt == nil {
		t.Fatalf("GetProviderByName 异常：got=%+v err=%v", got, err)
	}
	list, err := s.ListProviders(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListProviders 异常：len=%d err=%v", len(list), err)
	}
	if err := s.DeleteProviderGuarded(ctx, p1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProvider(ctx, p1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后应返回 ErrNotFound，实际 %v", err)
	}
}

func TestStoreKeylessProviderLifecycle(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	// 无密钥云账号创建：Credentials 为空、CredentialsHint 非空。
	p, err := s.CreateProvider(ctx, ProviderInput{
		Name:            "gcp-wif",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    4,
		Config:          json.RawMessage(`{"project_id":"demo","auth_mode":"wif_oidc"}`),
		CredentialsHint: "wif:sa@demo.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)",
	})
	if err != nil {
		t.Fatalf("创建无密钥云账号失败：%v", err)
	}
	if p.HasCredentials {
		t.Fatal("无密钥云账号 HasCredentials 应为 false")
	}
	if p.CredentialsHint != "wif:sa@demo.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)" {
		t.Fatalf("CredentialsHint = %q", p.CredentialsHint)
	}
	creds, err := s.DecryptProviderCredentials(ctx, p.ID)
	if err != nil || creds != nil {
		t.Fatalf("无密钥云账号 DecryptProviderCredentials 应返回 nil, nil，实际 (%q, %v)", creds, err)
	}

	// 更新无密钥云账号配置与 hint。
	updated, err := s.UpdateProviderGuarded(ctx, p.ID, ProviderInput{
		Name:            "gcp-wif",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    6,
		Config:          json.RawMessage(`{"project_id":"demo-2","auth_mode":"wif_oidc"}`),
		CredentialsHint: "wif:sa2@demo-2.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)",
	}, false)
	if err != nil {
		t.Fatalf("更新无密钥云账号失败：%v", err)
	}
	if updated.HasCredentials || updated.CredentialsHint != "wif:sa2@demo-2.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)" {
		t.Fatalf("更新无密钥云账号结果异常：%+v", updated)
	}

	// 传统密钥账号通过 ClearCredentials=true 切换为无密钥模式并清空旧密文。
	pKey, err := s.CreateProvider(ctx, ProviderInput{
		Name:            "gcp-migrate",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    2,
		Credentials:     []byte(`{"private_key":"old-secret"}`),
		CredentialsHint: "  old@demo (key:12345678)  ",
	})
	if err != nil || !pKey.HasCredentials || pKey.CredentialsHint != "old@demo (key:12345678)" {
		t.Fatalf("创建密钥账号失败：p=%+v err=%v", pKey, err)
	}
	if _, err := s.UpdateProviderGuarded(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		Credentials:      []byte(`{"private_key":"conflict"}`),
		CredentialsHint:  "conflict",
		ClearCredentials: true,
	}, false); err == nil {
		t.Fatal("ClearCredentials=true 与非空 Credentials 冲突时应失败")
	}
	if _, err := s.UpdateProviderGuarded(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		ClearCredentials: true,
	}, false); err == nil {
		t.Fatal("ClearCredentials=true 且无 CredentialsHint 应失败")
	}
	migrated, err := s.UpdateProviderGuarded(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		Config:           json.RawMessage(`{"project_id":"demo","auth_mode":"wif_oidc"}`),
		CredentialsHint:  "wif:sa@demo (sub:kiln:cloud:gcp:gcp-migrate)",
		ClearCredentials: true,
	}, false)
	if err != nil {
		t.Fatalf("切换为无密钥模式失败：%v", err)
	}
	if migrated.HasCredentials || migrated.CredentialsHint != "wif:sa@demo (sub:kiln:cloud:gcp:gcp-migrate)" {
		t.Fatalf("切换后状态异常：%+v", migrated)
	}
	if plain, err := s.DecryptProviderCredentials(ctx, pKey.ID); err != nil || plain != nil {
		t.Fatalf("清空密文后 DecryptProviderCredentials 应返回 nil, nil，实际 (%q, %v)", plain, err)
	}
}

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
		CPU: 4, MemoryBytes: 16 * testGiB, MaxJobs: 1, Spot: true, HourlyCostUSD: 0.14, Priority: 50, MaxInstances: 3,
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
		CPU: 8, MemoryBytes: 32 * testGiB, MaxJobs: 4, Spot: true, HourlyCostUSD: 0.22, Priority: 10, MaxInstances: 2,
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
		CPU: 4, MemoryBytes: 16 * testGiB, MaxJobs: 2, Spot: false, HourlyCostUSD: 0.32, Priority: 20, MaxInstances: 4, QueueGraceSeconds: 30,
	}, false)
	if err != nil || upd.Name != "win-ondemand-4c" || upd.Spot || upd.Pool != "win" || upd.MaxJobs != 2 {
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
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 2, Spot: true, MaxInstances: 2,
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
		MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: 3,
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
			CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true, MaxInstances: 5,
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

func TestStoreStateSQLConstantsMatchEnums(t *testing.T) {
	t.Parallel()
	parseLiterals := func(sqlList string) []string {
		var out []string
		for part := range strings.SplitSeq(sqlList, ",") {
			out = append(out, strings.Trim(strings.TrimSpace(part), "'"))
		}
		return out
	}

	allInstStates := []InstanceState{
		InstanceCreating, InstanceBooting, InstanceOnline, InstanceDraining,
		InstanceDeleting, InstanceTerminated, InstanceFailed,
	}
	var wantActiveInst, wantTermInst []string
	for _, st := range allInstStates {
		if st.Active() {
			wantActiveInst = append(wantActiveInst, string(st))
		}
		if st.Terminal() {
			wantTermInst = append(wantTermInst, string(st))
		}
	}
	if got := parseLiterals(activeInstanceStatesSQL); !slices.Equal(got, wantActiveInst) {
		t.Fatalf("activeInstanceStatesSQL=%v 与 InstanceState.Active()=%v 不一致", got, wantActiveInst)
	}
	if got := parseLiterals(terminalInstanceStatesSQL); !slices.Equal(got, wantTermInst) {
		t.Fatalf("terminalInstanceStatesSQL=%v 与 InstanceState.Terminal()=%v 不一致", got, wantTermInst)
	}

	allDiskStates := []CacheDiskState{
		CacheDiskCreating, CacheDiskAttached, CacheDiskIdle, CacheDiskDeleting,
		CacheDiskDeleted, CacheDiskFailed,
	}
	var wantActiveDisk []string
	for _, st := range allDiskStates {
		if st.Active() {
			wantActiveDisk = append(wantActiveDisk, string(st))
		}
	}
	if got := parseLiterals(activeCacheDiskStatesSQL); !slices.Equal(got, wantActiveDisk) {
		t.Fatalf("activeCacheDiskStatesSQL=%v 与 CacheDiskState.Active()=%v 不一致", got, wantActiveDisk)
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

func TestStoreWithTxRollback(t *testing.T) {
	t.Parallel()
	s, db := newTestStore(t)
	ctx := t.Context()

	sentinel := errors.New("abort tx")
	err := db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.WithTx(tx)
		if _, err := as.CreateProvider(ctx, ProviderInput{
			Name: "gcp-rollback", Kind: "gcp", Enabled: true, MaxInstances: 2,
			Credentials: []byte("secret"), CredentialsHint: "hint",
		}); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("应返回回滚错误，实际 %v", err)
	}
	if _, err := s.GetProviderByName(ctx, "gcp-rollback"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("外层事务回滚后不应残留云账号记录，实际 %v", err)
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

func TestStoreZoneHealthRecordingAnd24hDecay(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	p, tpl := mustCreateProviderAndTemplate(t, s)
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	if err := s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", t0); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordZonePreempt(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-a", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordZoneSuccess(ctx, p.ID, tpl.ID, "us-central1-b", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}

	list, err := s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListZoneHealth = %+v err=%v", list, err)
	}
	if list[0].Zone != "us-central1-a" || list[0].StockoutCount != 2 || list[0].PreemptCount != 1 || list[0].SuccessCount != 1 {
		t.Fatalf("us-central1-a 窗口内累计计数异常：%+v", list[0])
	}
	if list[1].Zone != "us-central1-b" || list[1].StockoutCount != 0 || list[1].PreemptCount != 0 || list[1].SuccessCount != 1 {
		t.Fatalf("us-central1-b 计数异常：%+v", list[1])
	}

	// 超过 24h 窗口后再记录一次缺货与抢占 -> 自动重置旧计数为 1（不叠加旧计数）。
	afterWindow := t0.Add(28 * time.Hour)
	if err := s.RecordZoneStockout(ctx, p.ID, tpl.ID, "us-central1-a", afterWindow); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordZonePreempt(ctx, p.ID, tpl.ID, "us-central1-a", afterWindow); err != nil {
		t.Fatal(err)
	}
	list2, err := s.ListZoneHealth(ctx, p.ID, tpl.ID)
	if err != nil || len(list2) != 2 {
		t.Fatalf("24h 衰减后 ListZoneHealth = %+v err=%v", list2, err)
	}
	if list2[0].StockoutCount != 1 || list2[0].PreemptCount != 1 || list2[0].SuccessCount != 1 {
		t.Fatalf("超过 24h 窗口后应自动重置缺货与抢占计数为 1：%+v", list2[0])
	}
	if list2[0].LastStockoutAt == nil || !list2[0].LastStockoutAt.Equal(afterWindow) ||
		list2[0].LastPreemptAt == nil || !list2[0].LastPreemptAt.Equal(afterWindow) {
		t.Fatalf("窗口重置后最近故障时间应刷新为 %v：%+v", afterWindow, list2[0])
	}
}

func TestStoreScalePolicy(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()

	got, err := s.ScalePolicy(ctx)
	if err != nil || got != ScalePolicyBalanced {
		t.Fatalf("默认扩容策略应为 balanced，实际 got=%q err=%v", got, err)
	}

	wantProfiles := map[ScalePolicy]ScalePolicyProfile{
		ScalePolicyFrugal: {
			ReuseSlack: 180 * time.Second, ShortJobMax: 120 * time.Second, GraceMultiplier: 2.0,
			MinParallelTimeSaved: 120 * time.Second, MaxParallelCostPerSavedMinute: 0.008,
		},
		ScalePolicyBalanced: {
			ReuseSlack: 60 * time.Second, ShortJobMax: 60 * time.Second, GraceMultiplier: 1.0,
			MinParallelTimeSaved: 60 * time.Second, MaxParallelCostPerSavedMinute: 0.020,
		},
		ScalePolicyFast: {
			ReuseSlack: 0, ShortJobMax: 0, GraceMultiplier: 0.0,
			MinParallelTimeSaved: 15 * time.Second, MaxParallelCostPerSavedMinute: 0.100,
		},
		ScalePolicy(""): {
			ReuseSlack: 60 * time.Second, ShortJobMax: 60 * time.Second, GraceMultiplier: 1.0,
			MinParallelTimeSaved: 60 * time.Second, MaxParallelCostPerSavedMinute: 0.020,
		},
	}
	for pol, want := range wantProfiles {
		if prof := pol.Profile(); prof != want {
			t.Fatalf("策略 %q 参数表 = %+v，期望 %+v", pol, prof, want)
		}
	}

	if parsed, err := ParseScalePolicy("  FRUGAL \n"); err != nil || parsed != ScalePolicyFrugal {
		t.Fatalf("ParseScalePolicy 规范化失败：parsed=%q err=%v", parsed, err)
	}
	for _, invalid := range []string{"", "   ", "turbo", "aggressive"} {
		if _, err := ParseScalePolicy(invalid); err == nil {
			t.Fatalf("ParseScalePolicy(%q) 应返回错误", invalid)
		}
	}

	for _, pol := range []ScalePolicy{ScalePolicyFrugal, ScalePolicyFast, ScalePolicyBalanced} {
		if err := s.SetScalePolicy(ctx, pol); err != nil {
			t.Fatalf("SetScalePolicy(%q) 失败：%v", pol, err)
		}
		got, err = s.ScalePolicy(ctx)
		if err != nil || got != pol {
			t.Fatalf("读取策略 = %q err=%v，期望 %q", got, err, pol)
		}
	}

	if err := s.SetScalePolicy(ctx, ScalePolicy("invalid")); err == nil {
		t.Fatal("写入非法策略应返回错误")
	}
	if err := s.SetScalePolicy(ctx, ""); err == nil {
		t.Fatal("写入空策略应返回错误")
	}
	got, err = s.ScalePolicy(ctx)
	if err != nil || got != ScalePolicyBalanced {
		t.Fatalf("非法写入后原策略不应被覆盖，实际 got=%q err=%v", got, err)
	}
}
