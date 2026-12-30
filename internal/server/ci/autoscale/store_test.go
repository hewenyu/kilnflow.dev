package autoscale

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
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
