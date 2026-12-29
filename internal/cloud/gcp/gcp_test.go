package gcp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func testRSAKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试 RSA 密钥失败：%v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("编码 PKCS#8 私钥失败：%v", err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return key, pemStr
}

func testServiceAccountJSON(t *testing.T, pemStr, keyID, tokenURI string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "kiln-ci-proj",
		"private_key_id": keyID,
		"private_key":    pemStr,
		"client_email":   "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com",
		"token_uri":      tokenURI,
	})
	if err != nil {
		t.Fatalf("序列化测试服务账号 JSON 失败：%v", err)
	}
	return b
}

func verifyJWT(t *testing.T, assertion string, pub *rsa.PublicKey, wantEmail, wantKid, wantAud string) {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT 段数 = %d，期望 3", len(parts))
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("解码 JWT header 失败：%v", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		t.Fatalf("解析 JWT header 失败：%v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" || hdr.Kid != wantKid {
		t.Fatalf("JWT header = %+v，期望 alg=RS256 typ=JWT kid=%q", hdr, wantKid)
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("解码 JWT claims 失败：%v", err)
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatalf("解析 JWT claims 失败：%v", err)
	}
	wantScope := computeScope + " " + cloudPlatformReadOnlyScope
	if claims.Iss != wantEmail || claims.Scope != wantScope || claims.Aud != wantAud {
		t.Fatalf("JWT claims = %+v，期望 iss=%q scope=%q aud=%q", claims, wantEmail, wantScope, wantAud)
	}
	if claims.Exp-claims.Iat != 3600 {
		t.Fatalf("JWT 有效期 = %ds，期望 3600s", claims.Exp-claims.Iat)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("解码 JWT 签名失败：%v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("校验 JWT RS256 签名失败：%v", err)
	}
}

func TestCredentialsHint(t *testing.T) {
	t.Parallel()

	key, pemPKCS8 := testRSAKey(t)
	saWithKeyID := testServiceAccountJSON(t, pemPKCS8, "abcdef1234567890", defaultOAuthURL)
	hint, err := CredentialsHint(saWithKeyID)
	if err != nil {
		t.Fatalf("CredentialsHint 失败：%v", err)
	}
	want := "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com (key:abcdef12)"
	if hint != want {
		t.Fatalf("hint = %q，期望 %q", hint, want)
	}
	if strings.Contains(hint, "34567890") || strings.Contains(hint, "PRIVATE KEY") {
		t.Fatalf("hint 不应泄露完整密钥信息：%q", hint)
	}

	pkcs1PEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	saNoKeyID := testServiceAccountJSON(t, pkcs1PEM, "", defaultOAuthURL)
	hint, err = CredentialsHint(saNoKeyID)
	if err != nil {
		t.Fatalf("PKCS#1 CredentialsHint 失败：%v", err)
	}
	if hint != "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com" {
		t.Fatalf("无 key_id 时 hint = %q", hint)
	}

	badCases := []string{
		``,
		`not json`,
		`{"type":"authorized_user","client_email":"a@b","private_key":"x"}`,
		`{"type":"service_account","private_key":"x"}`,
		`{"type":"service_account","client_email":"a@b","private_key":"not-pem"}`,
	}
	for _, raw := range badCases {
		if _, err := CredentialsHint([]byte(raw)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法凭据 %q 应返回 ErrInvalidConfig，实际 %v", raw, err)
		}
	}
}

func TestConfigAndSanitizeLabel(t *testing.T) {
	t.Parallel()

	pcfg, err := ParseProviderConfig([]byte(`{"project_id":"my-proj"}`))
	if err != nil {
		t.Fatalf("ParseProviderConfig 失败：%v", err)
	}
	if pcfg.Network != defaultNetwork || pcfg.ClusterTag != defaultClusterTag {
		t.Fatalf("ProviderConfig 默认值异常：%+v", pcfg)
	}

	tcfg, err := ParseTemplateConfig([]byte(`{"machine_type":"e2-standard-4","image":"projects/p/global/images/family/kiln","zones":["us-central1-a","us-central1-b","us-central1-a"]}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig 失败：%v", err)
	}
	if tcfg.DiskSizeGB != 50 || tcfg.DiskType != "pd-balanced" || !tcfg.HasExternalIP() {
		t.Fatalf("TemplateConfig 默认值异常：%+v", tcfg)
	}
	if !slices.Equal(tcfg.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("Zones 去重保序失败：%v", tcfg.Zones)
	}

	tcfgNoExt, err := ParseTemplateConfig([]byte(`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"external_ip":false}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig(external_ip=false) 失败：%v", err)
	}
	if tcfgNoExt.HasExternalIP() {
		t.Fatalf("显式 external_ip=false 应生效")
	}

	for _, bad := range []string{
		`{}`,
		`{"machine_type":"e2","image":"img","zones":[]}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"disk_size_gb":-1}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"runner_download_url":"ftp://bad"}`,
	} {
		if _, err := ParseTemplateConfig([]byte(bad)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法模板 %s 应返回 ErrInvalidConfig，实际 %v", bad, err)
		}
	}

	labelCases := []struct{ in, want string }{
		{"Kiln_Prod-01", "kiln_prod-01"},
		{"  My/Cluster@2026! ", "my-cluster-2026"},
		{strings.Repeat("a", 80), strings.Repeat("a", 63)},
		{"///", ""},
	}
	for _, tc := range labelCases {
		if got := SanitizeLabel(tc.in); got != tc.want {
			t.Errorf("SanitizeLabel(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

func TestJWTAuthAndTokenCaching(t *testing.T) {
	t.Parallel()

	key, pemStr := testRSAKey(t)
	var tokenCalls atomic.Int32
	var projectCalls atomic.Int32

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			n := tokenCalls.Add(1)
			if err := r.ParseForm(); err != nil {
				t.Errorf("解析表单失败：%v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if got := r.FormValue("grant_type"); got != jwtGrantType {
				t.Errorf("grant_type = %q", got)
			}
			verifyJWT(t, r.FormValue("assertion"), &key.PublicKey,
				"kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com", "key123456789", srv.URL+"/oauth/token")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600,"token_type":"Bearer"}`, n)
		case "/compute/v1/projects/kiln-ci-proj":
			projectCalls.Add(1)
			wantTok := fmt.Sprintf("Bearer tok-%d", tokenCalls.Load())
			if got := r.Header.Get("Authorization"); got != wantTok {
				t.Errorf("Authorization = %q，期望 %q", got, wantTok)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"kiln-ci-proj"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/oauth/token"),
		WithNow(nowFn),
	)
	creds := testServiceAccountJSON(t, pemStr, "key123456789", "https://oauth2.googleapis.com/token")
	cfg := []byte(`{"project_id":"kiln-ci-proj"}`)

	hint, err := drv.ValidateProviderConfig(cfg, creds)
	if err != nil || hint != "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com (key:key12345)" {
		t.Fatalf("ValidateProviderConfig = (%q, %v)", hint, err)
	}
	p, err := drv.Open(cfg, creds)
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}

	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("第 1 次 TestConnection 失败：%v", err)
	}
	advance(54 * time.Minute)
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("缓存期内 TestConnection 失败：%v", err)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("缓存期内应只换取 1 次令牌，实际 %d", got)
	}

	advance(2 * time.Minute) // 距离过期只剩 4 分钟（< 5 分钟提前刷新阈值）
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("刷新期 TestConnection 失败：%v", err)
	}
	if got := tokenCalls.Load(); got != 2 {
		t.Fatalf("接近过期时应刷新令牌，期望 2 次，实际 %d", got)
	}
	if got := projectCalls.Load(); got != 3 {
		t.Fatalf("TestConnection 应访问项目端点 3 次，实际 %d", got)
	}
}

func TestCreateInstanceMultiZoneFallbackAndSpotPayload(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var mu sync.Mutex
	var attemptedZones []string
	var lastReqID string
	var capturedPayload insertInstanceRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/compute/v1/projects/kiln-ci-proj/zones/"), "/")
		zone := parts[0]

		mu.Lock()
		attemptedZones = append(attemptedZones, zone)
		lastReqID = r.URL.Query().Get("requestId")
		mu.Unlock()

		switch zone {
		case "us-central1-a":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"zone exhausted","errors":[{"reason":"ZONE_RESOURCE_POOL_EXHAUSTED","message":"pool exhausted"}]}}`)
		case "us-central1-b":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"quota exceeded","errors":[{"reason":"QUOTA_EXCEEDED","message":"CPUS quota exceeded"}]}}`)
		case "us-central1-c":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"backend temporarily unavailable"}}`)
		case "us-central1-f":
			var body insertInstanceRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("解码创建请求体失败：%v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			capturedPayload = body
			mu.Unlock()
			fmt.Fprint(w, `{"targetLink":"https://www.googleapis.com/compute/v1/projects/kiln-ci-proj/zones/us-central1-f/instances/kiln-vm-1"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open(
		[]byte(`{"project_id":"kiln-ci-proj","network":"global/networks/ci-net","subnetwork":"ci-sub","cluster_tag":"Prod/Main","service_account_email":"vm-sa@kiln-ci-proj.iam.gserviceaccount.com"}`),
		testServiceAccountJSON(t, pemStr, "k1", srv.URL+"/token"),
	)
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}

	tplJSON := json.RawMessage(`{
		"machine_type": "e2-standard-4",
		"image": "projects/kiln-ci-proj/global/images/family/kiln-linux-ci",
		"disk_size_gb": 80,
		"disk_type": "pd-ssd",
		"zones": ["us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"],
		"external_ip": false,
		"runner_download_url": "https://downloads.example.com/kiln-runner",
		"startup_extra": "echo extra-hook",
		"network_tags": ["kiln-runner", "egress"]
	}`)
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:                    "kiln-vm-1",
		ProviderID:              7,
		TemplateID:              42,
		Platform:                "linux/amd64",
		Spot:                    true,
		RequestID:               "11111111-2222-3333-4444-555555555555",
		TemplateConfig:          tplJSON,
		ServerURL:               "https://ci.example.com",
		EnrollToken:             "secret'token",
		RunnerName:              "gcp-runner-1",
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      7200,
	})
	if err != nil {
		t.Fatalf("CreateInstance 失败：%v", err)
	}

	wantZones := []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"}
	if !slices.Equal(attemptedZones, wantZones) {
		t.Fatalf("尝试的可用区顺序 = %v，期望 %v", attemptedZones, wantZones)
	}
	if lastReqID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("requestId = %q", lastReqID)
	}
	if res.Zone != "us-central1-f" {
		t.Fatalf("res.Zone = %q，期望 us-central1-f", res.Zone)
	}
	if !strings.HasSuffix(res.ProviderRef, "/zones/us-central1-f/instances/kiln-vm-1") {
		t.Fatalf("res.ProviderRef = %q", res.ProviderRef)
	}

	assertSpotCreatePayload(t, capturedPayload)
}

func assertSpotCreatePayload(t *testing.T, payload insertInstanceRequest) {
	t.Helper()

	wantLabels := map[string]string{
		"managed-by":    "kiln",
		"kiln-cluster":  "prod-main",
		"kiln-provider": "7",
		"kiln-template": "42",
	}
	for k, v := range wantLabels {
		if payload.Labels[k] != v {
			t.Fatalf("标签 %s = %q，期望 %q", k, payload.Labels[k], v)
		}
	}
	if payload.Scheduling == nil ||
		payload.Scheduling.ProvisioningModel != "SPOT" ||
		payload.Scheduling.InstanceTerminationAction != "DELETE" ||
		payload.Scheduling.OnHostMaintenance != "TERMINATE" ||
		payload.Scheduling.AutomaticRestart {
		t.Fatalf("Spot scheduling 字段不符：%+v", payload.Scheduling)
	}
	if payload.MachineType != "zones/us-central1-f/machineTypes/e2-standard-4" {
		t.Fatalf("machineType = %q", payload.MachineType)
	}
	if len(payload.Disks) != 1 || payload.Disks[0].InitializeParams.DiskSizeGB != 80 ||
		payload.Disks[0].InitializeParams.DiskType != "zones/us-central1-f/diskTypes/pd-ssd" {
		t.Fatalf("disks = %+v", payload.Disks)
	}
	if len(payload.NetworkInterfaces) != 1 ||
		payload.NetworkInterfaces[0].Subnetwork != "regions/us-central1/subnetworks/ci-sub" ||
		len(payload.NetworkInterfaces[0].AccessConfigs) != 0 {
		t.Fatalf("networkInterfaces = %+v", payload.NetworkInterfaces)
	}
	if payload.Tags == nil || !slices.Equal(payload.Tags.Items, []string{"kiln-runner", "egress"}) {
		t.Fatalf("network tags = %+v", payload.Tags)
	}
	if len(payload.ServiceAccounts) != 1 || payload.ServiceAccounts[0].Email != "vm-sa@kiln-ci-proj.iam.gserviceaccount.com" {
		t.Fatalf("serviceAccounts = %+v", payload.ServiceAccounts)
	}
	if payload.Metadata == nil || len(payload.Metadata.Items) != 1 ||
		payload.Metadata.Items[0].Key != "startup-script" {
		t.Fatalf("metadata = %+v", payload.Metadata)
	}
	script := payload.Metadata.Items[0].Value
	for _, wantSub := range []string{
		"export KILN_SERVER='https://ci.example.com'",
		"export KILN_ENROLL_TOKEN='secret'\\''token'",
		"export KILN_RUNNER_NAME='gcp-runner-1'",
		"echo extra-hook",
		"curl -fsSL 'https://downloads.example.com/kiln-runner'",
		"exec kiln-runner run-ephemeral --cloud-metadata gcp --poweroff-on-exit --idle-timeout 600s --first-idle-timeout 300s --max-lifetime 7200s",
	} {
		if !strings.Contains(script, wantSub) {
			t.Errorf("Linux startup script 缺少 %q：\n%s", wantSub, script)
		}
	}
}

func TestTestConnectionErrorsAndNonSpot(t *testing.T) {
	t.Parallel()

	if Driver().Kind() != cloud.KindGCP {
		t.Fatalf("Driver().Kind() = %q，期望 gcp", Driver().Kind())
	}

	_, pemStr := testRSAKey(t)
	var projectStatus atomic.Int32
	var gotPayload insertInstanceRequest
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case r.URL.Path == "/compute/v1/projects/p":
			w.WriteHeader(int(projectStatus.Load()))
			fmt.Fprint(w, `{"error":{"message":"denied"}}`)
		case r.Method == http.MethodPost:
			var body insertInstanceRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotPayload = body
			mu.Unlock()
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	projectStatus.Store(http.StatusForbidden)
	if err := p.TestConnection(t.Context()); !cloud.IsKind(err, cloud.ErrAuth) {
		t.Fatalf("403 应返回 ErrAuth，实际 %v", err)
	}
	projectStatus.Store(http.StatusNotFound)
	if err := p.TestConnection(t.Context()); !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("404 应返回 ErrNotFound，实际 %v", err)
	}

	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "on-demand-vm",
		Spot:           false,
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"]}`),
	})
	if err != nil {
		t.Fatalf("按需实例创建失败：%v", err)
	}
	if res.ProviderRef != "projects/p/zones/us-central1-a/instances/on-demand-vm" {
		t.Fatalf("缺少 targetLink 时的兜底 ProviderRef = %q", res.ProviderRef)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPayload.Scheduling != nil {
		t.Fatalf("非 Spot 实例不应设置 scheduling：%+v", gotPayload.Scheduling)
	}
	if len(gotPayload.NetworkInterfaces) != 1 || len(gotPayload.NetworkInterfaces[0].AccessConfigs) != 1 {
		t.Fatalf("默认应配置 External NAT accessConfig：%+v", gotPayload.NetworkInterfaces)
	}
}

func TestCreateInstanceAllZonesStockoutAndNonFallbackError(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	t.Run("全部可用区缺货返回 ErrStockout", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"ZONE_RESOURCE_POOL_EXHAUSTED"}}`)
		}))
		defer srv.Close()

		drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
		p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-1",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
		})
		if !errors.Is(err, cloud.ErrStockout) || !cloud.IsKind(err, cloud.ErrStockout) {
			t.Fatalf("期望 ErrStockout，实际 %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("期望尝试 2 个可用区，实际 %d", calls.Load())
		}
	})

	t.Run("认证错误立即终止不回退其他可用区", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"permission denied","errors":[{"reason":"forbidden"}]}}`)
		}))
		defer srv.Close()

		drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
		p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-1",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
		})
		if !cloud.IsKind(err, cloud.ErrAuth) {
			t.Fatalf("期望 ErrAuth，实际 %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("非容量错误不应继续尝试其他可用区，实际调用 %d 次", calls.Load())
		}
	})
}

func TestWindowsStartupScript(t *testing.T) {
	t.Parallel()

	tpl, err := ParseTemplateConfig([]byte(`{
		"machine_type": "e2-standard-4",
		"image": "projects/p/global/images/family/kiln-win",
		"zones": ["us-central1-a"],
		"runner_download_url": "https://downloads.example.com/kiln-runner.exe",
		"startup_extra": "Write-Host 'booting'"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	key, script := buildStartupScript(cloud.CreateSpec{
		Name:        "kiln-win-1",
		Platform:    "windows/amd64",
		ServerURL:   "https://ci.example.com",
		EnrollToken: "win'tok$1",
		RunnerName:  "win-runner-1",
	}, tpl)

	if key != "windows-startup-script-ps1" {
		t.Fatalf("metadata key = %q，期望 windows-startup-script-ps1", key)
	}
	for _, wantSub := range []string{
		"$env:KILN_SERVER = 'https://ci.example.com'",
		"$env:KILN_ENROLL_TOKEN = 'win''tok$1'",
		"$env:KILN_RUNNER_NAME = 'win-runner-1'",
		"Write-Host 'booting'",
		"Invoke-WebRequest -UseBasicParsing -Uri 'https://downloads.example.com/kiln-runner.exe'",
		"& kiln-runner run-ephemeral --cloud-metadata gcp --poweroff-on-exit",
	} {
		if !strings.Contains(script, wantSub) {
			t.Errorf("Windows startup script 缺少 %q：\n%s", wantSub, script)
		}
	}
	if strings.Contains(script, "--token") {
		t.Fatalf("不应通过命令行参数传递令牌：\n%s", script)
	}
}

func TestDeleteInstanceSafetyGuardAndIdempotency(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	instances := map[string]gcpInstanceResource{
		"kiln-ok": {
			Name:   "kiln-ok",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln"},
		},
		"prod-db": {
			Name:   "prod-db",
			Labels: map[string]string{"managed-by": "terraform", "kiln-cluster": "kiln"},
		},
		"other-cluster-vm": {
			Name:   "other-cluster-vm",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "staging"},
		},
	}

	var mu sync.Mutex
	var deletedNames []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		name := lastPathSegment(r.URL.Path)
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			inst, ok := instances[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(inst)
		case http.MethodDelete:
			deletedNames = append(deletedNames, name)
			delete(instances, name)
			fmt.Fprint(w, `{"status":"RUNNING"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "prod-db", Zone: "us-central1-a"}); err == nil {
		t.Fatalf("非 Kiln 实例必须拒绝删除")
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "other-cluster-vm", Zone: "us-central1-a", ClusterTag: "kiln"}); err == nil {
		t.Fatalf("其他集群的实例必须拒绝删除")
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "already-gone", Zone: "us-central1-a"}); err != nil {
		t.Fatalf("404 删除应幂等成功，实际 %v", err)
	}

	mu.Lock()
	if len(deletedNames) != 0 {
		t.Fatalf("被拦截或 404 的实例绝不能发出 DELETE，实际删除了 %v", deletedNames)
	}
	mu.Unlock()

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{
		ProviderRef: "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a/instances/kiln-ok",
	}); err != nil {
		t.Fatalf("合规实例删除失败：%v", err)
	}

	mu.Lock()
	gotDeleted := slices.Clone(deletedNames)
	mu.Unlock()
	if !slices.Equal(gotDeleted, []string{"kiln-ok"}) {
		t.Fatalf("实际 DELETE 列表 = %v，期望 [kiln-ok]", gotDeleted)
	}
}

func TestListInstancesParsingAndPagination(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var seenFilters []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.URL.Path != "/compute/v1/projects/p/aggregated/instances" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q, _ := url.ParseQuery(r.URL.RawQuery)
		seenFilters = append(seenFilters, q.Get("filter"))

		switch q.Get("pageToken") {
		case "":
			fmt.Fprint(w, `{
				"items": {
					"zones/us-central1-b": {
						"instances": [{
							"name": "kiln-b-1",
							"zone": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b",
							"selfLink": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b/instances/kiln-b-1",
							"status": "RUNNING",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster"},
							"creationTimestamp": "2026-12-28T08:15:30.123Z"
						}]
					}
				},
				"nextPageToken": "page-2"
			}`)
		case "page-2":
			fmt.Fprint(w, `{
				"items": {
					"zones/us-central1-a": {
						"instances": [{
							"name": "kiln-a-1",
							"status": "STAGING",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster"},
							"creationTimestamp": "2026-12-28T08:10:00Z"
						}]
					}
				}
			}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	got, err := p.ListInstances(t.Context(), cloud.ListFilter{ClusterTag: "My/Cluster"})
	if err != nil {
		t.Fatalf("ListInstances 失败：%v", err)
	}
	wantFilter := "labels.managed-by=kiln AND labels.kiln-cluster=my-cluster"
	if !slices.Equal(seenFilters, []string{wantFilter, wantFilter}) {
		t.Fatalf("filter 查询参数 = %v，期望每页均为 %q", seenFilters, wantFilter)
	}
	if len(got) != 2 {
		t.Fatalf("返回实例数 = %d，期望 2", len(got))
	}
	if got[0].Zone != "us-central1-a" || got[0].Name != "kiln-a-1" || got[0].Status != "STAGING" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Zone != "us-central1-b" || got[1].Name != "kiln-b-1" || got[1].Status != "RUNNING" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if !got[1].CreatedAt.Equal(time.Date(2026, 12, 28, 8, 15, 30, 123000000, time.UTC)) {
		t.Fatalf("got[1].CreatedAt = %v", got[1].CreatedAt)
	}
}

func TestCreateInstanceAsyncZoneOperationFallback(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var pollsA, pollsB atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-a","status":"RUNNING","targetLink":"projects/p/zones/z-a/instances/vm-1"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-a":
			if pollsA.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-a","status":"RUNNING"}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-a","status":"DONE","error":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED","message":"zone a exhausted"}]}}`)
		case "/compute/v1/projects/p/zones/z-b/instances":
			fmt.Fprint(w, `{"name":"op-b","status":"PENDING","targetLink":"projects/p/zones/z-b/instances/vm-1"}`)
		case "/compute/v1/projects/p/zones/z-b/operations/op-b":
			if pollsB.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-b","status":"RUNNING"}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-b","status":"DONE","targetLink":"projects/p/zones/z-b/instances/vm-1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-1",
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
	})
	if err != nil {
		t.Fatalf("异步回退到 z-b 应成功，实际 %v", err)
	}
	if res.Zone != "z-b" || pollsA.Load() < 2 || pollsB.Load() < 2 {
		t.Fatalf("异步轮询与回退结果异常：res=%+v pollsA=%d pollsB=%d", res, pollsA.Load(), pollsB.Load())
	}
}

func TestCreateInstanceAsyncBadJSONAndAuthError(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	mode := "bad-json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			if mode == "bad-json" {
				fmt.Fprint(w, `{not-json`)
				return
			}
			fmt.Fprint(w, `{"name":"op-err","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-err":
			fmt.Fprint(w, `{"name":"op-err","status":"DONE","error":{"errors":[{"code":"PERMISSIONS_ERROR","message":"denied"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`)
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-bad", TemplateConfig: tpl}); !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("损坏 JSON 应返回 ErrTransient，实际 %v", err)
	}
	mode = "op-perm"
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-perm", TemplateConfig: tpl}); !cloud.IsKind(err, cloud.ErrAuth) {
		t.Fatalf("异步权限错误应返回 ErrAuth 且不继续回退，实际 %v", err)
	}
}

func TestDeleteInstanceAsyncZoneOperationPolling(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var delPolls atomic.Int32
	failOp := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"name":"kiln-del","labels":{"managed-by":"kiln","kiln-cluster":"kiln"}}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodDelete:
			fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/operations/op-del":
			if delPolls.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
				return
			}
			if failOp {
				fmt.Fprint(w, `{"name":"op-del","status":"DONE","error":{"errors":[{"code":"BACKEND_ERROR","message":"delete failed"}]}}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-del","status":"DONE"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	failOp = true
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("delete 异步操作失败应返回错误，实际 %v", err)
	}
	failOp = false
	delPolls.Store(0)
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); err != nil {
		t.Fatalf("delete 异步操作成功应返回 nil，实际 %v", err)
	}
	if delPolls.Load() < 2 {
		t.Fatalf("delete 应轮询至 DONE，实际轮询 %d 次", delPolls.Load())
	}
}

func TestEndpointValidationAndSAErrorRedaction(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	for _, rawCfg := range []string{
		`{"project_id":"p","api_url":"http://compute.example.com"}`,
		`{"project_id":"p","token_url":"https://user:pass@oauth2.googleapis.com/token"}`,
		`{"project_id":"p","api_url":"https://compute.googleapis.com?foo=bar"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"sa@p.iam.gserviceaccount.com","wif_subject":"sub","sts_url":"http://sts.example.com/v1/token"}`,
		`{"project_id":"p","auth_mode":"wif_oidc","wif_audience":"aud","impersonate_service_account":"sa@p.iam.gserviceaccount.com","wif_subject":"sub","iam_credentials_url":"https://user:pass@iam.example.com"}`,
	} {
		if _, err := ParseProviderConfig([]byte(rawCfg)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法端点配置 %s 应被 endpoint.Check 拒绝，实际 %v", rawCfg, err)
		}
	}

	// 非法 SA token_uri（明文非本机 HTTP / 含 userinfo / 含 query）必须被拒绝。
	for _, badURI := range []string{
		"http://attacker.example.com/token",
		"https://u:secretpass@oauth2.googleapis.com/token",
		"https://oauth2.googleapis.com/token?x=1",
	} {
		saJSON := testServiceAccountJSON(t, pemStr, "key12345678", badURI)
		_, err := CredentialsHint(saJSON)
		if !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法 token_uri %q 应返回 ErrInvalidConfig，实际 %v", badURI, err)
		}
		if err != nil && strings.Contains(err.Error(), "secretpass") {
			t.Errorf("错误信息泄露了 URL userinfo：%v", err)
		}
	}

	// SA 换取 OAuth token 报错回显 assertion 时必须脱敏。
	const keyID = "supersecretkeyid1234"
	var seenAssertion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		seenAssertion = r.FormValue("assertion")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"bad assertion %s for %s"}`, seenAssertion, keyID)
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, keyID, srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	err = p.TestConnection(t.Context())
	if !cloud.IsKind(err, cloud.ErrAuth) {
		t.Fatalf("期望 ErrAuth，实际 %v", err)
	}
	if seenAssertion == "" || strings.Contains(err.Error(), seenAssertion) || strings.Contains(err.Error(), keyID) {
		t.Fatalf("SA OAuth 错误信息泄露了 JWT 断言或密钥 ID：%v", err)
	}
}

func TestZoneOperation404SafetyForCreateAndDelete(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var getCalls atomic.Int32
	var disappearAfter atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"name":"op-create-404","status":"RUNNING"}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodGet:
			n := getCalls.Add(1)
			limit := disappearAfter.Load()
			if limit > 0 && n >= limit {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"instance gone"}}`)
				return
			}
			fmt.Fprint(w, `{"name":"kiln-del","labels":{"managed-by":"kiln","kiln-cluster":"kiln"}}`)
		case r.URL.Path == "/compute/v1/projects/p/zones/z-a/instances/kiln-del" && r.Method == http.MethodDelete:
			fmt.Fprint(w, `{"name":"op-del-404","status":"RUNNING"}`)
		case strings.Contains(r.URL.Path, "/operations/"):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"operation not found"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(15*time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-op-404",
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`),
	})
	if !cloud.IsKind(err, cloud.ErrTransient) || cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("CreateInstance 轮询操作 404 应返回 ErrTransient 而非 ErrNotFound，实际 %v", err)
	}

	getCalls.Store(0)
	disappearAfter.Store(0)
	err = p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"})
	if !cloud.IsKind(err, cloud.ErrTransient) || cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("DeleteInstance 操作 404 且 VM 仍在时应超时返 ErrTransient，实际 %v", err)
	}
	if getCalls.Load() < 2 {
		t.Fatalf("DeleteInstance 操作 404 后必须回退轮询实例状态，实际 GET 次数 %d", getCalls.Load())
	}

	getCalls.Store(0)
	disappearAfter.Store(3)
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "kiln-del", Zone: "z-a"}); err != nil {
		t.Fatalf("DeleteInstance 操作 404 后实例确认消失应返回 nil，实际 %v", err)
	}
	if getCalls.Load() != 3 {
		t.Fatalf("期望 GET 3 次（标签核验 + 存活 + 404 确认），实际 %d", getCalls.Load())
	}
}

func TestZoneOperationPollTransientRetryAndEmptyStatus(t *testing.T) {
	t.Parallel()

	d := time.Second
	maxDelay := 5 * time.Second
	wantDelays := []time.Duration{2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for _, want := range wantDelays {
		d = nextPollDelay(d, maxDelay)
		if d != want {
			t.Fatalf("nextPollDelay 退避序列偏差：got %v want %v", d, want)
		}
	}

	_, pemStr := testRSAKey(t)
	var polls atomic.Int32
	var emptyMode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-retry","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-retry":
			if emptyMode.Load() {
				fmt.Fprint(w, `{}`)
				return
			}
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":{"code":503,"message":"backend busy"}}`)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"code":429,"message":"rate limited"}}`)
			case 3:
				fmt.Fprint(w, `{"name":"op-retry","status":"RUNNING"}`)
			default:
				fmt.Fprint(w, `{"name":"op-retry","status":"DONE","targetLink":"projects/p/zones/z-a/instances/vm-ok"}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(time.Second),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`)
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-ok", TemplateConfig: tpl})
	if err != nil {
		t.Fatalf("503/429 瞬态抖动应重试恢复成功，实际 %v", err)
	}
	if res.Zone != "z-a" || polls.Load() != 4 {
		t.Fatalf("重试恢复结果异常：res=%+v polls=%d", res, polls.Load())
	}

	emptyMode.Store(true)
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-empty", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("轮询响应缺少 status 字段应返 ErrTransient 而非静默当 DONE，实际 %v", err)
	}
}

func TestZoneOperationWaitTimeoutAndCancel(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var cancelCh chan struct{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/p/zones/z-a/instances":
			fmt.Fprint(w, `{"name":"op-slow","status":"RUNNING"}`)
		case "/compute/v1/projects/p/zones/z-a/operations/op-slow":
			mu.Lock()
			ch := cancelCh
			cancelCh = nil
			mu.Unlock()
			if ch != nil {
				close(ch)
			}
			fmt.Fprint(w, `{"name":"op-slow","status":"RUNNING"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
		WithOpWaitTimeout(15*time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a"]}`)

	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-timeout", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("轮询超时应返回包装 DeadlineExceeded 的 ErrTransient，实际 %v", err)
	}

	drvLong := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(5*time.Millisecond),
		WithOpWaitTimeout(5*time.Second),
	)
	pLong, err := drvLong.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	polled := make(chan struct{})
	mu.Lock()
	cancelCh = polled
	mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-polled
		cancel()
	}()
	_, err = pLong.CreateInstance(ctx, cloud.CreateSpec{Name: "vm-cancel", TemplateConfig: tpl})
	if !cloud.IsKind(err, cloud.ErrTransient) || !errors.Is(err, context.Canceled) {
		t.Fatalf("轮询被取消应返回包装 Canceled 的 ErrTransient，实际 %v", err)
	}
}
