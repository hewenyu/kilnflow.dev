package gcp

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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
	if pcfg.Network != defaultNetwork || pcfg.ClusterTag != cloud.DefaultClusterTag {
		t.Fatalf("ProviderConfig 默认值异常：%+v", pcfg)
	}

	tcfg, err := ParseTemplateConfig([]byte(`{"machine_type":"e2-standard-4","image":"projects/p/global/images/family/kiln","zones":["us-central1-a","us-central1-b","us-central1-a"]}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig 失败：%v", err)
	}
	if tcfg.DiskSizeGB != 50 || tcfg.DiskType != "pd-balanced" || tcfg.EffectiveCacheDiskType() != "pd-balanced" || !tcfg.HasExternalIP() ||
		tcfg.NetworkTier != NetworkTierStandard || tcfg.EffectiveNetworkTier() != NetworkTierStandard {
		t.Fatalf("TemplateConfig 默认值异常：%+v", tcfg)
	}
	if (TemplateConfig{}).EffectiveNetworkTier() != NetworkTierStandard {
		t.Fatalf("零值 TemplateConfig.EffectiveNetworkTier() 应返回 STANDARD")
	}
	if (TemplateConfig{NetworkTier: " premium "}).EffectiveNetworkTier() != NetworkTierPremium {
		t.Fatalf("EffectiveNetworkTier() 应去空白并转大写")
	}
	if !slices.Equal(tcfg.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("Zones 去重保序失败：%v", tcfg.Zones)
	}

	tcfgHyper, err := ParseTemplateConfig([]byte(`{"machine_type":"c4a-standard-4","image":"img","disk_type":"hyperdisk-balanced","zones":["us-central1-a"]}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig(hyperdisk) 失败：%v", err)
	}
	if tcfgHyper.EffectiveCacheDiskType() != "hyperdisk-balanced" {
		t.Fatalf("EffectiveCacheDiskType() = %q，期望回退为 hyperdisk-balanced", tcfgHyper.EffectiveCacheDiskType())
	}

	tcfgCustomCache, err := ParseTemplateConfig([]byte(`{"machine_type":"e2-standard-4","image":"img","disk_type":"pd-balanced","cache_disk_type":"zones/us-central1-a/diskTypes/pd-ssd","zones":["us-central1-a"]}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig(cache_disk_type) 失败：%v", err)
	}
	if tcfgCustomCache.EffectiveCacheDiskType() != "zones/us-central1-a/diskTypes/pd-ssd" {
		t.Fatalf("EffectiveCacheDiskType() = %q，期望显式 cache_disk_type", tcfgCustomCache.EffectiveCacheDiskType())
	}

	tcfgNoExt, err := ParseTemplateConfig([]byte(`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"external_ip":false}`))
	if err != nil {
		t.Fatalf("ParseTemplateConfig(external_ip=false) 失败：%v", err)
	}
	if tcfgNoExt.HasExternalIP() {
		t.Fatalf("显式 external_ip=false 应生效")
	}

	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"network_tier":""}`, NetworkTierStandard},
		{`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"network_tier":"  "}`, NetworkTierStandard},
		{`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"network_tier":"standard"}`, NetworkTierStandard},
		{`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"network_tier":"premium"}`, NetworkTierPremium},
		{`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"],"network_tier":" PREMIUM "}`, NetworkTierPremium},
	} {
		got, err := ParseTemplateConfig([]byte(tc.raw))
		if err != nil {
			t.Fatalf("ParseTemplateConfig(%s) 失败：%v", tc.raw, err)
		}
		if got.NetworkTier != tc.want || got.EffectiveNetworkTier() != tc.want {
			t.Fatalf("ParseTemplateConfig(%s) NetworkTier=(%q, %q)，期望 %q", tc.raw, got.NetworkTier, got.EffectiveNetworkTier(), tc.want)
		}
	}

	for _, bad := range []string{
		`{}`,
		`{"machine_type":"e2","image":"img","zones":[]}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"disk_size_gb":-1}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"disk_type":"pd balanced"}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"cache_disk_type":"   "}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"cache_disk_type":"pd ssd"}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"cache_disk_type":"pd\tssd"}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"runner_download_url":"ftp://bad"}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"network_tier":"FAST"}`,
		`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"network_tier":"standard_plus"}`,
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
	if gotPayload.NetworkInterfaces[0].AccessConfigs[0].NetworkTier != NetworkTierStandard {
		t.Fatalf("默认 accessConfig.networkTier = %q，期望 %q", gotPayload.NetworkInterfaces[0].AccessConfigs[0].NetworkTier, NetworkTierStandard)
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

func TestDriverParseTemplateCacheConfig(t *testing.T) {
	t.Parallel()

	drv := Driver()
	if _, ok := drv.(cloud.CacheDiskDriver); !ok {
		t.Fatalf("GCP Driver 必须实现 cloud.CacheDiskDriver")
	}

	cases := []struct {
		name     string
		raw      string
		wantType string
		wantZone []string
	}{
		{
			name:     "省略盘型回退默认 pd-balanced 并去重可用区",
			raw:      `{"zones":[" us-central1-a ","us-central1-a","","us-central1-b"]}`,
			wantType: defaultDiskType,
			wantZone: []string{"us-central1-a", "us-central1-b"},
		},
		{
			name:     "未设 cache_disk_type 时回退 disk_type",
			raw:      `{"disk_type":"hyperdisk-balanced","zones":["us-central1-a"]}`,
			wantType: "hyperdisk-balanced",
			wantZone: []string{"us-central1-a"},
		},
		{
			name:     "cache_disk_type 优先于 disk_type",
			raw:      `{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-a"]}`,
			wantType: "pd-ssd",
			wantZone: []string{"us-central1-a"},
		},
		{
			name:     "空配置回退默认盘型",
			raw:      ``,
			wantType: defaultDiskType,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := cloud.ParseTemplateCacheConfig(drv, []byte(tc.raw))
			if got.DiskType != tc.wantType || !slices.Equal(got.Zones, tc.wantZone) {
				t.Fatalf("ParseTemplateCacheConfig = %+v，期望 DiskType=%q Zones=%v", got, tc.wantType, tc.wantZone)
			}
		})
	}
}

func TestDriverNormalizeTemplateConfigAndClusterTag(t *testing.T) {
	t.Parallel()

	drv := Driver()
	raw := []byte(`{"machine_type":" e2-standard-4 ","image":" img ","zones":["us-central1-a","us-central1-a"],"network_tier":"premium"}`)
	norm, err := cloud.NormalizeTemplateConfig(drv, raw)
	if err != nil {
		t.Fatalf("NormalizeTemplateConfig 失败：%v", err)
	}
	var got TemplateConfig
	if err := json.Unmarshal(norm, &got); err != nil {
		t.Fatalf("反序列化归一化配置失败：%v", err)
	}
	if got.MachineType != "e2-standard-4" || got.Image != "img" || got.DiskSizeGB != defaultDiskSizeGB ||
		got.DiskType != defaultDiskType || got.NetworkTier != NetworkTierPremium || !slices.Equal(got.Zones, []string{"us-central1-a"}) {
		t.Fatalf("归一化结果异常：%+v", got)
	}
	if _, err := cloud.NormalizeTemplateConfig(drv, []byte(`{"machine_type":"e2","image":"img","zones":["us-central1-a"],"cache_disk_type":"   "}`)); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("纯空白 cache_disk_type 应返回 ErrInvalidConfig，实际 %v", err)
	}
	if tag := cloud.NormalizeClusterTag(drv, ""); tag != cloud.DefaultClusterTag {
		t.Fatalf("空标签应回退默认值 %q，实际 %q", cloud.DefaultClusterTag, tag)
	}
	if tag := cloud.NormalizeClusterTag(drv, " Prod/Main "); tag != "prod-main" {
		t.Fatalf("NormalizeClusterTag = %q，期望 prod-main", tag)
	}
}
