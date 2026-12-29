package autoscale

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	updated, err := s.UpdateProvider(ctx, p1.ID, ProviderInput{
		Name: "gcp-prod-renamed", Kind: "gcp", Enabled: false, MaxInstances: 8,
		Config: json.RawMessage(`{"project_id":"demo-2"}`),
	})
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
	if err := s.DeleteProvider(ctx, p1.ID); err != nil {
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
	updated, err := s.UpdateProvider(ctx, p.ID, ProviderInput{
		Name:            "gcp-wif",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    6,
		Config:          json.RawMessage(`{"project_id":"demo-2","auth_mode":"wif_oidc"}`),
		CredentialsHint: "wif:sa2@demo-2.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)",
	})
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
	if _, err := s.UpdateProvider(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		Credentials:      []byte(`{"private_key":"conflict"}`),
		CredentialsHint:  "conflict",
		ClearCredentials: true,
	}); err == nil {
		t.Fatal("ClearCredentials=true 与非空 Credentials 冲突时应失败")
	}
	if _, err := s.UpdateProvider(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		ClearCredentials: true,
	}); err == nil {
		t.Fatal("ClearCredentials=true 且无 CredentialsHint 应失败")
	}
	migrated, err := s.UpdateProvider(ctx, pKey.ID, ProviderInput{
		Name:             "gcp-migrate",
		Kind:             "gcp",
		Enabled:          true,
		MaxInstances:     2,
		Config:           json.RawMessage(`{"project_id":"demo","auth_mode":"wif_oidc"}`),
		CredentialsHint:  "wif:sa@demo (sub:kiln:cloud:gcp:gcp-migrate)",
		ClearCredentials: true,
	})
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

	upd, err := s.UpdateTemplate(ctx, t1.ID, TemplateInput{
		ProviderID: p.ID, Name: "win-ondemand-4c", Pool: "win", ScaleMode: ScaleModeAuto,
		Platforms: []string{"windows/amd64"}, Executors: []string{"host", "msvc"},
		CPU: 4, MemoryBytes: 16 * testGiB, MaxJobs: 2, Spot: false, HourlyCostUSD: 0.32, Priority: 20, MaxInstances: 4, QueueGraceSeconds: 30,
	})
	if err != nil || upd.Name != "win-ondemand-4c" || upd.Spot || upd.Pool != "win" || upd.MaxJobs != 2 {
		t.Fatalf("UpdateTemplate 异常：%+v err=%v", upd, err)
	}

	if err := s.DeleteTemplate(ctx, t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTemplate(ctx, t2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后应返回 ErrNotFound，实际 %v", err)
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
		if err := db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, phase, acquire_request_id) VALUES ($1, 1, $2, 'running', '') RETURNING id`, jobID, runnerID).Scan(&attID); err != nil {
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
