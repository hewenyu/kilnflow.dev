package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func TestWIFConfigValidationAndCredentialsHint(t *testing.T) {
	t.Parallel()

	validCfg := []byte(`{
		"project_id": "kiln-ci-proj",
		"auth_mode": "wif_oidc",
		"wif_audience": "//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc",
		"impersonate_service_account": "kiln-control@kiln-ci-proj.iam.gserviceaccount.com",
		"wif_subject": "kiln:cloud:gcp:prod"
	}`)

	drv := NewDriver()
	hint, err := drv.ValidateProviderConfig(validCfg, nil)
	if err != nil {
		t.Fatalf("ValidateProviderConfig(WIF) 失败：%v", err)
	}
	wantHint := "wif:kiln-control@kiln-ci-proj.iam.gserviceaccount.com (sub:kiln:cloud:gcp:prod)"
	if hint != wantHint {
		t.Fatalf("hint = %q，期望 %q", hint, wantHint)
	}

	if _, err := drv.ValidateProviderConfig(validCfg, []byte(`{"type":"service_account"}`)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("WIF 模式附带凭据 JSON 应返回 ErrInvalidConfig，实际 %v", err)
	}
	if _, err := drv.Open(validCfg, nil); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("未注入 OIDCSigner 时 Open 应返回 ErrInvalidConfig，实际 %v", err)
	}

	badConfigs := []string{
		`{"project_id":"p","auth_mode":"unknown_mode"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","impersonate_service_account":"sa@p.iam.gserviceaccount.com","wif_subject":"sub"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"not-an-email","wif_subject":"sub"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"sa@p.iam.gserviceaccount.com"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"sa@p.iam.gserviceaccount.com","wif_subject":"sub","sts_url":"ftp://bad"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"sa@p.iam.gserviceaccount.com","wif_subject":"sub","iam_credentials_url":"not-a-url"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"ctl@p.iam.gserviceaccount.com","wif_subject":"sub","service_account_email":"CTL@p.iam.gserviceaccount.com"}`,
	}
	for _, raw := range badConfigs {
		if _, err := ParseProviderConfig([]byte(raw)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法 WIF 配置 %s 应返回 ErrInvalidConfig，实际 %v", raw, err)
		}
	}
}

type fakeWIFHarness struct {
	srv          *httptest.Server
	stsCalls     atomic.Int32
	iamCalls     atomic.Int32
	computeCalls atomic.Int32

	mu       sync.Mutex
	payloads []insertInstanceRequest
}

func newFakeWIFHarness(t *testing.T, wantAudience, controlSA, projectID string, nowFn func() time.Time) *fakeWIFHarness {
	t.Helper()
	h := &fakeWIFHarness{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/token" && r.Method == http.MethodPost:
			h.handleSTS(t, w, r, wantAudience)
		case r.URL.Path == "/v1/projects/-/serviceAccounts/"+controlSA+":generateAccessToken" && r.Method == http.MethodPost:
			h.handleIAM(t, w, r, nowFn)
		case r.URL.Path == "/compute/v1/projects/"+projectID && r.Method == http.MethodGet:
			h.handleProjectGet(t, w, r, projectID)
		case strings.HasPrefix(r.URL.Path, "/compute/v1/projects/"+projectID+"/zones/") && r.Method == http.MethodPost:
			h.handleInsertInstance(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeWIFHarness) handleSTS(t *testing.T, w http.ResponseWriter, r *http.Request, wantAudience string) {
	t.Helper()
	n := h.stsCalls.Add(1)
	var req stsExchangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("解码 STS 请求失败：%v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.GrantType != stsGrantType ||
		req.Audience != wantAudience ||
		req.Scope != cloudPlatformScope ||
		req.RequestedTokenType != stsRequestedTokenType ||
		req.SubjectTokenType != stsSubjectTokenType ||
		req.SubjectToken != fmt.Sprintf("oidc-jwt-%d", n) {
		t.Errorf("STS 请求体不符：%+v", req)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":"fed-tok-%d","expires_in":3600,"token_type":"Bearer"}`, n)
}

func (h *fakeWIFHarness) handleIAM(t *testing.T, w http.ResponseWriter, r *http.Request, nowFn func() time.Time) {
	t.Helper()
	n := h.iamCalls.Add(1)
	wantAuth := fmt.Sprintf("Bearer fed-tok-%d", n)
	if got := r.Header.Get("Authorization"); got != wantAuth {
		t.Errorf("IAM Authorization = %q，期望 %q", got, wantAuth)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req generateAccessTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("解码 IAM 请求失败：%v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	wantScopes := []string{computeScope, cloudPlatformReadOnlyScope}
	if !slices.Equal(req.Scope, wantScopes) {
		t.Errorf("IAM scope = %v，期望 %v", req.Scope, wantScopes)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	expireAt := nowFn().Add(time.Hour).Format(time.RFC3339)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"accessToken":"gcp-access-%d","expireTime":%q}`, n, expireAt)
}

func (h *fakeWIFHarness) handleProjectGet(t *testing.T, w http.ResponseWriter, r *http.Request, projectID string) {
	t.Helper()
	h.computeCalls.Add(1)
	wantAuth := fmt.Sprintf("Bearer gcp-access-%d", h.iamCalls.Load())
	if got := r.Header.Get("Authorization"); got != wantAuth {
		t.Errorf("Compute Authorization = %q，期望 %q", got, wantAuth)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	fmt.Fprintf(w, `{"name":%q}`, projectID)
}

func (h *fakeWIFHarness) handleInsertInstance(w http.ResponseWriter, r *http.Request) {
	var body insertInstanceRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	h.payloads = append(h.payloads, body)
	h.mu.Unlock()
	fmt.Fprint(w, `{"targetLink":"projects/kiln-ci-proj/zones/us-central1-a/instances/vm"}`)
}

func (h *fakeWIFHarness) capturedPayloads() []insertInstanceRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]insertInstanceRequest, len(h.payloads))
	copy(out, h.payloads)
	return out
}

func TestWIFTwoStepExchangeCachingAutoRenewalAndVMSAIsolation(t *testing.T) {
	t.Parallel()

	const (
		wantAudience  = "//iam.googleapis.com/projects/123456/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
		wantSubject   = "kiln:cloud:gcp:prod"
		controlSA     = "kiln-control@kiln-ci-proj.iam.gserviceaccount.com"
		vmRuntimeSA   = "kiln-vm-worker@kiln-ci-proj.iam.gserviceaccount.com"
		computeProjID = "kiln-ci-proj"
	)

	var (
		clockMu   sync.Mutex
		now       = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		signCalls atomic.Int32
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	h := newFakeWIFHarness(t, wantAudience, controlSA, computeProjID, nowFn)
	signer := OIDCSignerFunc(func(_ context.Context, audience, subject string, ttl time.Duration) (string, error) {
		if audience != wantAudience || subject != wantSubject || ttl != wifOIDCTokenTTL {
			return "", fmt.Errorf("signer 参数异常：aud=%q sub=%q ttl=%s", audience, subject, ttl)
		}
		return fmt.Sprintf("oidc-jwt-%d", signCalls.Add(1)), nil
	})

	drv := NewDriver(
		WithHTTPClient(h.srv.Client()),
		WithAPIURL(h.srv.URL),
		WithSTSURL(h.srv.URL+"/v1/token"),
		WithIAMCredentialsURL(h.srv.URL),
		WithOIDCSigner(signer),
		WithNow(nowFn),
	)

	cfgNoVMSA := []byte(fmt.Sprintf(`{
		"project_id": %q,
		"auth_mode": "wif_oidc",
		"wif_audience": %q,
		"impersonate_service_account": %q,
		"wif_subject": %q
	}`, computeProjID, wantAudience, controlSA, wantSubject))
	p, err := drv.Open(cfgNoVMSA, nil)
	if err != nil {
		t.Fatalf("Open(WIF) 失败：%v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Go(func() { errs[i] = p.TestConnection(t.Context()) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发 TestConnection[%d] 失败：%v", i, err)
		}
	}
	if signCalls.Load() != 1 || h.stsCalls.Load() != 1 || h.iamCalls.Load() != 1 {
		t.Fatalf("缓存期内应只换券 1 次：sign=%d sts=%d iam=%d", signCalls.Load(), h.stsCalls.Load(), h.iamCalls.Load())
	}

	advance(54 * time.Minute)
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("缓存期内 TestConnection 失败：%v", err)
	}
	if h.iamCalls.Load() != 1 {
		t.Fatalf("距离过期 6 分钟时不应续期，iamCalls=%d", h.iamCalls.Load())
	}

	advance(2 * time.Minute)
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("续期后 TestConnection 失败：%v", err)
	}
	if signCalls.Load() != 2 || h.stsCalls.Load() != 2 || h.iamCalls.Load() != 2 {
		t.Fatalf("接近过期应触发第 2 次换券：sign=%d sts=%d iam=%d", signCalls.Load(), h.stsCalls.Load(), h.iamCalls.Load())
	}

	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"]}`)
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-no-sa", TemplateConfig: tpl}); err != nil {
		t.Fatalf("CreateInstance(无 VM SA) 失败：%v", err)
	}

	cfgWithVMSA := []byte(fmt.Sprintf(`{
		"project_id": %q,
		"auth_mode": "wif_oidc",
		"wif_audience": %q,
		"impersonate_service_account": %q,
		"wif_subject": %q,
		"service_account_email": %q
	}`, computeProjID, wantAudience, controlSA, wantSubject, vmRuntimeSA))
	p2, err := drv.Open(cfgWithVMSA, nil)
	if err != nil {
		t.Fatalf("Open(WIF+VMSA) 失败：%v", err)
	}
	if _, err := p2.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-with-sa", TemplateConfig: tpl}); err != nil {
		t.Fatalf("CreateInstance(带独立 VM SA) 失败：%v", err)
	}

	payloads := h.capturedPayloads()
	if len(payloads) != 2 {
		t.Fatalf("期望捕获 2 次创建请求，实际 %d", len(payloads))
	}
	if len(payloads[0].ServiceAccounts) != 0 {
		t.Fatalf("默认未配置 service_account_email 时绝不能为 VM 绑定控制面 SA，实际：%+v", payloads[0].ServiceAccounts)
	}
	if len(payloads[1].ServiceAccounts) != 1 || payloads[1].ServiceAccounts[0].Email != vmRuntimeSA {
		t.Fatalf("显式配置 VM SA 时应只绑定 %q，实际：%+v", vmRuntimeSA, payloads[1].ServiceAccounts)
	}
}

func TestWIFErrorClassificationAndTokenRedaction(t *testing.T) {
	t.Parallel()

	const (
		secretOIDCJWT   = "eyJhbGciOiJSUzI1NiJ9.super-secret-oidc-payload.sig12345"
		secretFedTok    = "ya29.super-secret-federated-token-value"
		secretAccessTok = "ya29.super-secret-compute-access-token-value"
	)

	cases := []struct {
		name          string
		stsStatus     int
		stsBody       string
		iamStatus     int
		iamBody       string
		computeStatus int
		computeBody   string
		wantKind      cloud.ErrorKind
	}{
		{
			name:      "STS 缺少 OIDC 信任返回 ErrAuth 且脱敏 JWT",
			stsStatus: http.StatusBadRequest,
			stsBody:   fmt.Sprintf(`{"error":"invalid_grant","error_description":"OIDC token %s not trusted by pool"}`, secretOIDCJWT),
			wantKind:  cloud.ErrAuth,
		},
		{
			name:      "STS audience 无效返回 ErrInvalidConfig",
			stsStatus: http.StatusBadRequest,
			stsBody:   `{"error":"invalid_target","error_description":"invalid audience"}`,
			wantKind:  cloud.ErrInvalidConfig,
		},
		{
			name:      "STS 503 返回 ErrTransient",
			stsStatus: http.StatusServiceUnavailable,
			stsBody:   `{"error":"temporarily_unavailable"}`,
			wantKind:  cloud.ErrTransient,
		},
		{
			name:      "IAM 403 缺少 workloadIdentityUser 权限返回 ErrAuth 且脱敏联邦令牌",
			stsStatus: http.StatusOK,
			stsBody:   fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, secretFedTok),
			iamStatus: http.StatusForbidden,
			iamBody:   fmt.Sprintf(`{"error":{"code":403,"message":"Permission denied for bearer %s and jwt %s"}}`, secretFedTok, secretOIDCJWT),
			wantKind:  cloud.ErrAuth,
		},
		{
			name:      "IAM 404 控制面 SA 不存在返回 ErrInvalidConfig",
			stsStatus: http.StatusOK,
			stsBody:   fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, secretFedTok),
			iamStatus: http.StatusNotFound,
			iamBody:   `{"error":{"code":404,"message":"Not found; service account does not exist"}}`,
			wantKind:  cloud.ErrInvalidConfig,
		},
		{
			name:      "IAM 429 返回 ErrTransient",
			stsStatus: http.StatusOK,
			stsBody:   fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, secretFedTok),
			iamStatus: http.StatusTooManyRequests,
			iamBody:   `{"error":{"code":429,"message":"rate limit exceeded"}}`,
			wantKind:  cloud.ErrTransient,
		},
		{
			name:          "Compute 403 回显访问令牌返回 ErrAuth 且脱敏 accessToken",
			stsStatus:     http.StatusOK,
			stsBody:       fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, secretFedTok),
			iamStatus:     http.StatusOK,
			iamBody:       fmt.Sprintf(`{"accessToken":%q,"expireTime":"2026-12-29T13:00:00Z"}`, secretAccessTok),
			computeStatus: http.StatusForbidden,
			computeBody:   fmt.Sprintf(`{"error":{"code":403,"message":"Compute denied for bearer %s"}}`, secretAccessTok),
			wantKind:      cloud.ErrAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/sts":
					w.WriteHeader(tc.stsStatus)
					fmt.Fprint(w, tc.stsBody)
				case strings.HasPrefix(r.URL.Path, "/v1/projects/-/serviceAccounts/"):
					w.WriteHeader(tc.iamStatus)
					fmt.Fprint(w, tc.iamBody)
				default:
					w.WriteHeader(tc.computeStatus)
					fmt.Fprint(w, tc.computeBody)
				}
			}))
			defer srv.Close()

			drv := NewDriver(
				WithHTTPClient(srv.Client()),
				WithAPIURL(srv.URL),
				WithSTSURL(srv.URL+"/sts"),
				WithIAMCredentialsURL(srv.URL),
				WithOIDCSigner(OIDCSignerFunc(func(_ context.Context, _, _ string, _ time.Duration) (string, error) {
					return secretOIDCJWT, nil
				})),
			)
			p, err := drv.Open([]byte(`{
				"project_id":"p",
				"auth_mode":"wif_oidc",
				"wif_audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k",
				"impersonate_service_account":"sa@p.iam.gserviceaccount.com",
				"wif_subject":"kiln:cloud:gcp:p"
			}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			err = p.TestConnection(t.Context())
			if !cloud.IsKind(err, tc.wantKind) {
				t.Fatalf("期望错误类型 %s，实际 %v", tc.wantKind, err)
			}
			errMsg := err.Error()
			if strings.Contains(errMsg, secretOIDCJWT) || strings.Contains(errMsg, secretFedTok) || strings.Contains(errMsg, secretAccessTok) {
				t.Fatalf("错误消息绝不能泄露令牌原文：%s", errMsg)
			}
		})
	}
}

func TestExplicitServiceAccountKeyAuthModeCompatibility(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"sa-tok","expires_in":3600}`)
		case "/compute/v1/projects/kiln-ci-proj":
			if r.Header.Get("Authorization") != "Bearer sa-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"name":"kiln-ci-proj"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/oauth/token"))
	creds := testServiceAccountJSON(t, pemStr, "k12345678", srv.URL+"/oauth/token")
	cfg := []byte(`{"project_id":"kiln-ci-proj","auth_mode":"service_account_key"}`)
	hint, err := drv.ValidateProviderConfig(cfg, creds)
	if err != nil || !strings.HasPrefix(hint, "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com") {
		t.Fatalf("显式 service_account_key 模式校验失败：hint=%q err=%v", hint, err)
	}
	p, err := drv.Open(cfg, creds)
	if err != nil {
		t.Fatalf("显式 service_account_key Open 失败：%v", err)
	}
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("显式 service_account_key TestConnection 失败：%v", err)
	}
}

func TestWIFDiagnoseConnectionAndIdentityIsolation(t *testing.T) {
	t.Parallel()

	const (
		wantAudience = "//iam.googleapis.com/projects/123456/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
		wantSubject  = "kiln:cloud:gcp:gcp-wif"
		controlSA    = "kiln-control@my-proj.iam.gserviceaccount.com"
		vmRuntimeSA  = "kiln-vm-only@my-proj.iam.gserviceaccount.com"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sts":
			fmt.Fprint(w, `{"access_token":"fed-1","expires_in":3600}`)
		case "/v1/projects/-/serviceAccounts/" + controlSA + ":generateAccessToken":
			fmt.Fprintf(w, `{"accessToken":"gcp-1","expireTime":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
		case "/compute/v1/projects/my-proj":
			fmt.Fprint(w, `{"name":"my-proj"}`)
		case "/compute/v1/projects/my-proj/aggregated/instances":
			fmt.Fprint(w, `{"items":{}}`)
		case "/compute/v1/projects/my-proj/global/networks/ci-net":
			fmt.Fprint(w, `{"name":"ci-net"}`)
		case "/compute/v1/projects/my-proj/regions/us-central1/subnetworks/ci-sub":
			fmt.Fprint(w, `{"name":"ci-sub","region":"regions/us-central1","network":"projects/my-proj/global/networks/ci-net"}`)
		case "/v1/projects/my-proj:testIamPermissions":
			perms := append(slices.Clone(iamProbePermissions), iamPermServiceAccountActAs)
			_ = json.NewEncoder(w).Encode(testIAMPermissionsResponse{Permissions: perms})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithResourceManagerURL(srv.URL),
		WithSTSURL(srv.URL+"/sts"),
		WithIAMCredentialsURL(srv.URL),
		WithOIDCSigner(OIDCSignerFunc(func(_ context.Context, _, _ string, _ time.Duration) (string, error) {
			return "oidc-jwt-diag", nil
		})),
	)

	cfg := []byte(fmt.Sprintf(`{
		"project_id": "my-proj",
		"network": "global/networks/ci-net",
		"subnetwork": "regions/us-central1/subnetworks/ci-sub",
		"cluster_tag": "prod-ci",
		"service_account_email": %q,
		"auth_mode": "wif_oidc",
		"wif_audience": %q,
		"impersonate_service_account": %q,
		"wif_subject": %q
	}`, vmRuntimeSA, wantAudience, controlSA, wantSubject))
	p, err := drv.Open(cfg, nil)
	if err != nil {
		t.Fatalf("Open(WIF) 失败：%v", err)
	}
	rep, err := cloud.DiagnoseConnection(t.Context(), p)
	if err != nil || !rep.OK {
		t.Fatalf("DiagnoseConnection(WIF) 失败：rep=%+v err=%v", rep, err)
	}
	if rep.AuthMode != AuthModeWIFOIDC {
		t.Fatalf("AuthMode = %q，期望 %q", rep.AuthMode, AuthModeWIFOIDC)
	}
	wantID := fmt.Sprintf("%s (sub:%s)", controlSA, wantSubject)
	if rep.Identity != wantID || strings.Contains(rep.Identity, vmRuntimeSA) {
		t.Fatalf("Identity = %q，期望 %q（严禁混用 VM SA）", rep.Identity, wantID)
	}
	for _, wantCap := range []string{"auth", "compute.projects.get", "compute.instances.list", "compute.networks.get", "compute.subnetworks.get"} {
		if !slices.Contains(rep.Verified, wantCap) {
			t.Errorf("Verified 缺少 %q：%+v", wantCap, rep.Verified)
		}
	}
}
