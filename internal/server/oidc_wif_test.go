package server

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
)

func verifyJWTWithJWKS(t *testing.T, rawJWT string, jwks oidc.JWKS, wantIss, wantAud, wantSub string) string {
	t.Helper()
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT 段数 = %d，期望 3", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr.Alg != "RS256" || hdr.Kid == "" {
		t.Fatalf("JWT header 异常：%+v", hdr)
	}

	var matched *oidc.PublicJWK
	for i := range jwks.Keys {
		if jwks.Keys[i].Kid == hdr.Kid {
			matched = &jwks.Keys[i]
			break
		}
	}
	if matched == nil {
		t.Fatalf("JWKS 中找不到 kid=%q", hdr.Kid)
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(matched.N)
	if err != nil {
		t.Fatal(err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(matched.E)
	if err != nil {
		t.Fatal(err)
	}
	e := 0
	for _, b := range eBytes {
		e = (e << 8) | int(b)
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("RS256 验签失败：%v", err)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Iss string `json:"iss"`
		Aud string `json:"aud"`
		Sub string `json:"sub"`
		Jti string `json:"jti"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != wantIss || claims.Aud != wantAud || claims.Sub != wantSub || claims.Jti == "" {
		t.Fatalf("JWT claims 不符：%+v", claims)
	}
	return hdr.Kid
}

type fakeWIFGCPServer struct {
	srv          *httptest.Server
	tokenSeq     atomic.Int32
	mu           sync.Mutex
	handler      http.Handler
	verifiedKids []string
}

func newFakeWIFGCPServer(t *testing.T, initialHandler http.Handler, wantIssuer, wantAud, wantSub, controlSA, projectID string) *fakeWIFGCPServer {
	t.Helper()
	f := &fakeWIFGCPServer{handler: initialHandler}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sts/v1/token" && r.Method == http.MethodPost:
			var req struct {
				Audience     string `json:"audience"`
				SubjectToken string `json:"subjectToken"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			kid := verifyJWTWithJWKS(t, req.SubjectToken, f.fetchJWKS(t), wantIssuer, wantAud, wantSub)
			f.mu.Lock()
			f.verifiedKids = append(f.verifiedKids, kid)
			f.mu.Unlock()
			n := f.tokenSeq.Add(1)
			fmt.Fprintf(w, `{"access_token":"fed-%d","expires_in":3600}`, n)

		case r.URL.Path == "/v1/projects/-/serviceAccounts/"+controlSA+":generateAccessToken" && r.Method == http.MethodPost:
			n := f.tokenSeq.Load()
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer fed-%d", n) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"accessToken":"gcp-tok-%d","expireTime":%q}`, n, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))

		case r.URL.Path == "/compute/v1/projects/"+projectID && r.Method == http.MethodGet:
			n := f.tokenSeq.Load()
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer gcp-tok-%d", n) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"name":%q}`, projectID)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeWIFGCPServer) setHandler(h http.Handler) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

func (f *fakeWIFGCPServer) fetchJWKS(t *testing.T) oidc.JWKS {
	t.Helper()
	f.mu.Lock()
	h := f.handler
	f.mu.Unlock()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oidc/jwks.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /oidc/jwks.json status = %d", rec.Code)
	}
	var doc oidc.JWKS
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func (f *fakeWIFGCPServer) kids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.verifiedKids))
	copy(out, f.verifiedKids)
	return out
}

func TestServerOIDCRoutesAndWIFRestartRenewal(t *testing.T) {
	t.Parallel()

	const (
		publicURL  = "https://kiln.example.com"
		wantIssuer = publicURL + "/oidc"
		wantAud    = "//iam.googleapis.com/projects/998877/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
		wantSub    = "kiln:cloud:gcp:gcp-prod"
		controlSA  = "kiln-control@demo-proj.iam.gserviceaccount.com"
		projectID  = "demo-proj"
	)

	dbURL := pgtest.URL(t)
	dataDir := t.TempDir()
	newSrv := func() *Server {
		c := DefaultConfig()
		c.DatabaseURL = dbURL
		c.DataDir = dataDir
		c.AdminToken = testAdminToken
		c.MasterKey = testMasterKey
		c.PublicURL = publicURL
		s, err := New(t.Context(), c, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("New Server 失败：%v", err)
		}
		return s
	}

	srv1 := newSrv()
	h1 := srv1.Handler()
	for _, path := range []string{"/oidc/.well-known/openid-configuration", "/oidc/jwks.json"} {
		rec := httptest.NewRecorder()
		h1.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("初始化前 GET %s = %d，期望 404", path, rec.Code)
		}
	}

	fakeGCP := newFakeWIFGCPServer(t, h1, wantIssuer, wantAud, wantSub, controlSA, projectID)

	asStore1 := autoscale.NewStore(srv1.db, testMasterKey)
	cfgJSON := []byte(fmt.Sprintf(`{
		"project_id": %q,
		"auth_mode": "wif_oidc",
		"wif_audience": %q,
		"impersonate_service_account": %q,
		"wif_subject": %q,
		"api_url": %q,
		"sts_url": %q,
		"iam_credentials_url": %q
	}`, projectID, wantAud, controlSA, wantSub, fakeGCP.srv.URL, fakeGCP.srv.URL+"/sts/v1/token", fakeGCP.srv.URL))

	drv1 := gcp.NewDriver(gcp.WithHTTPClient(fakeGCP.srv.Client()), gcp.WithOIDCSigner(srv1.OIDC()))
	hint, err := drv1.ValidateProviderConfig(cfgJSON, nil)
	if err != nil {
		t.Fatalf("ValidateProviderConfig 失败：%v", err)
	}
	provRow, err := asStore1.CreateProvider(t.Context(), autoscale.ProviderInput{
		Name:            "gcp-prod",
		Kind:            string(cloud.KindGCP),
		Enabled:         true,
		MaxInstances:    3,
		Config:          cfgJSON,
		CredentialsHint: hint,
	})
	if err != nil {
		t.Fatalf("CreateProvider(WIF) 失败：%v", err)
	}

	creds1, err := asStore1.DecryptProviderCredentials(t.Context(), provRow.ID)
	if err != nil || creds1 != nil {
		t.Fatalf("无密钥账号 DecryptProviderCredentials = (%q, %v)", creds1, err)
	}
	p1, err := drv1.Open(provRow.Config, creds1)
	if err != nil {
		t.Fatalf("Open(1) 失败：%v", err)
	}
	if err := p1.TestConnection(t.Context()); err != nil {
		t.Fatalf("首次 WIF TestConnection 失败：%v", err)
	}

	recDisc := httptest.NewRecorder()
	h1.ServeHTTP(recDisc, httptest.NewRequest(http.MethodGet, "/oidc/.well-known/openid-configuration", nil))
	if recDisc.Code != http.StatusOK {
		t.Fatalf("初始化后 Discovery status = %d", recDisc.Code)
	}
	var disc oidc.DiscoveryDocument
	if err := json.Unmarshal(recDisc.Body.Bytes(), &disc); err != nil {
		t.Fatal(err)
	}
	if disc.Issuer != wantIssuer || disc.JWKSURI != publicURL+"/oidc/jwks.json" {
		t.Fatalf("Discovery 文档异常：%+v", disc)
	}

	// 模拟 Server 重启：关闭旧实例并从同一 Postgres 重建 Server 与 gcp.Driver，验证无缝续期。
	srv1.Close()
	srv2 := newSrv()
	defer srv2.Close()
	fakeGCP.setHandler(srv2.Handler())

	asStore2 := autoscale.NewStore(srv2.db, testMasterKey)
	loadedProv, err := asStore2.GetProviderByName(t.Context(), "gcp-prod")
	if err != nil {
		t.Fatalf("重启后读取云账号失败：%v", err)
	}
	creds2, err := asStore2.DecryptProviderCredentials(t.Context(), loadedProv.ID)
	if err != nil || creds2 != nil {
		t.Fatalf("重启后无密钥账号 DecryptProviderCredentials = (%q, %v)", creds2, err)
	}
	drv2 := gcp.NewDriver(gcp.WithHTTPClient(fakeGCP.srv.Client()), gcp.WithOIDCSigner(srv2.OIDC()))
	p2, err := drv2.Open(loadedProv.Config, creds2)
	if err != nil {
		t.Fatalf("重启后 Open 失败：%v", err)
	}
	if err := p2.TestConnection(t.Context()); err != nil {
		t.Fatalf("重启后 WIF 无缝续期 TestConnection 失败：%v", err)
	}

	kids := fakeGCP.kids()
	if len(kids) != 2 || kids[0] == "" || kids[0] != kids[1] {
		t.Fatalf("重启前后应复用同一把 DB 加密 OIDC 签名密钥，实际 verifiedKids=%v", kids)
	}
}
