package admin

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
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type fakeAdminWIFGCP struct {
	srv         *httptest.Server
	issuer      *oidc.Issuer
	failAuth    atomic.Bool
	failProject atomic.Bool
	tokenSeq    atomic.Int32

	mu          sync.Mutex
	allowedAud  string
	allowedSub  string
	controlSA   string
	verifiedKid []string
}

func newFakeAdminWIFGCP(t *testing.T, iss *oidc.Issuer, aud, sub, controlSA string) *fakeAdminWIFGCP {
	t.Helper()
	f := &fakeAdminWIFGCP{issuer: iss, allowedAud: aud, allowedSub: sub, controlSA: controlSA}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sts":
			f.handleSTS(t, w, r)
		case strings.HasPrefix(r.URL.Path, "/v1/projects/-/serviceAccounts/"):
			f.handleIAM(w, r)
		case strings.HasPrefix(r.URL.Path, "/compute/v1/projects/"):
			f.handleCompute(w, r)
		case strings.HasSuffix(r.URL.Path, ":testIamPermissions"):
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"no iam test permission"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAdminWIFGCP) handleSTS(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var body struct {
		Audience     string `json:"audience"`
		SubjectToken string `json:"subjectToken"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.failAuth.Load() {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"untrusted jwt %s"}`, body.SubjectToken)
		return
	}
	jwksRaw, err := f.issuer.PublishedJWKSJSON(r.Context())
	if err != nil || len(jwksRaw) == 0 {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_grant","error_description":"no published jwks"}`)
		return
	}
	var doc oidc.JWKS
	if err := json.Unmarshal(jwksRaw, &doc); err != nil {
		t.Fatal(err)
	}
	kid, ok := verifyTestOIDCJWT(body.SubjectToken, doc, f.issuer.IssuerURL(), f.allowedAud, f.allowedSub)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"jwt verification failed for %s"}`, body.SubjectToken)
		return
	}
	f.mu.Lock()
	f.verifiedKid = append(f.verifiedKid, kid)
	f.mu.Unlock()
	n := f.tokenSeq.Add(1)
	fmt.Fprintf(w, `{"access_token":"fed-secret-%d","expires_in":3600}`, n)
}

func (f *fakeAdminWIFGCP) handleIAM(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.URL.Path, f.controlSA+":generateAccessToken") {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"code":403,"message":"denied for %s"}}`, r.Header.Get("Authorization"))
		return
	}
	n := f.tokenSeq.Load()
	fmt.Fprintf(w, `{"accessToken":"gcp-secret-%d","expireTime":%q}`, n, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
}

func (f *fakeAdminWIFGCP) handleCompute(w http.ResponseWriter, r *http.Request) {
	if f.failProject.Load() || strings.Contains(r.URL.Path, "/projects/bad-proj") {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"code":403,"message":"project denied for %s"}}`, r.Header.Get("Authorization"))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/aggregated/instances") {
		fmt.Fprint(w, `{"items":{}}`)
		return
	}
	fmt.Fprint(w, `{"name":"good-proj"}`)
}

func verifyTestOIDCJWT(raw string, jwks oidc.JWKS, wantIss, wantAud, wantSub string) (string, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", false
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hdrBytes, &hdr) != nil || hdr.Alg != "RS256" {
		return "", false
	}
	var key *oidc.PublicJWK
	for i := range jwks.Keys {
		if jwks.Keys[i].Kid == hdr.Kid {
			key = &jwks.Keys[i]
			break
		}
	}
	if key == nil {
		return "", false
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil {
		return "", false
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil {
		return "", false
	}
	e := 0
	for _, b := range eBytes {
		e = (e << 8) | int(b)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, crypto.SHA256, digest[:], sig) != nil {
		return "", false
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var c struct {
		Iss string `json:"iss"`
		Aud string `json:"aud"`
		Sub string `json:"sub"`
	}
	if json.Unmarshal(claimsBytes, &c) != nil {
		return "", false
	}
	return hdr.Kid, c.Iss == wantIss && c.Aud == wantAud && c.Sub == wantSub
}

func extractReportDetail(err error) *apiv1.CloudConnectionReport {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return nil
	}
	for _, d := range ce.Details() {
		if v, verr := d.Value(); verr == nil {
			if rep, ok := v.(*apiv1.CloudConnectionReport); ok {
				return rep
			}
		}
	}
	return nil
}

func newTestAdminWIFClient(t *testing.T, db *store.DB, publicURL string, iss *oidc.Issuer, gcpSrv *httptest.Server) apiv1connect.AdminServiceClient {
	t.Helper()
	asStore := autoscale.NewStore(db, testMasterKey)
	drv := gcp.NewDriver(
		gcp.WithHTTPClient(gcpSrv.Client()),
		gcp.WithAPIURL(gcpSrv.URL),
		gcp.WithResourceManagerURL(gcpSrv.URL),
		gcp.WithSTSURL(gcpSrv.URL+"/sts"),
		gcp.WithIAMCredentialsURL(gcpSrv.URL),
		gcp.WithOIDCSigner(iss),
	)
	svc := New(Config{MasterKey: testMasterKey, PublicURL: publicURL}, Deps{
		DB:        db,
		Autoscale: asStore,
		Cloud:     cloud.NewRegistry(drv),
		OIDC:      iss,
		Hub:       notify.NewHub(),
		Log:       slog.New(slog.DiscardHandler),
	})
	keys := auth.NewKeys([]byte("tok"), []byte("cas"), testAdminToken)
	mux := http.NewServeMux()
	route, h := NewHandler(svc, keys)
	mux.Handle(route, h)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	authHeader := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("Authorization", "Bearer "+testAdminToken)
			return next(ctx, r)
		}
	})
	return apiv1connect.NewAdminServiceClient(ts.Client(), ts.URL, connect.WithInterceptors(authHeader))
}

func assertWIFCreatePreWriteValidation(t *testing.T, cl apiv1connect.AdminServiceClient, fakeGCP *fakeAdminWIFGCP, aud, sub, controlSA string) {
	t.Helper()
	ctx := t.Context()
	fakeGCP.failAuth.Store(true)
	_, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:                      "gcp-wif",
		Kind:                      "gcp",
		ProjectId:                 "good-proj",
		AuthMode:                  gcp.AuthModeWIFOIDC,
		WifAudience:               aud,
		ImpersonateServiceAccount: controlSA,
		ValidateConnection:        true,
	}))
	wantCode(t, "先探后写失败拒绝新建", err, connect.CodeFailedPrecondition)
	if repFail := extractReportDetail(err); repFail == nil || repFail.Ok || repFail.AuthMode != gcp.AuthModeWIFOIDC {
		t.Fatalf("失败应携带结构化 CloudConnectionReport detail：%v", repFail)
	}
	if strings.Contains(err.Error(), "fed-secret-") || strings.Contains(err.Error(), "gcp-secret-") {
		t.Fatalf("错误消息泄露了令牌：%v", err)
	}
	listAfterFail, err := cl.ListCloudProviders(ctx, req(&apiv1.ListCloudProvidersRequest{}))
	if err != nil || len(listAfterFail.Msg.Providers) != 0 {
		t.Fatalf("探测失败后绝不能写库，实际 providers=%v err=%v", listAfterFail.Msg.Providers, err)
	}

	fakeGCP.failAuth.Store(false)
	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:                      "gcp-wif",
		Kind:                      "gcp",
		ProjectId:                 "good-proj",
		ClusterTag:                "prod-ci",
		AuthMode:                  gcp.AuthModeWIFOIDC,
		WifAudience:               aud,
		ImpersonateServiceAccount: controlSA,
		ValidateConnection:        true,
	}))
	if err != nil {
		t.Fatalf("WIF 先探后写新建失败：%v", err)
	}
	p := created.Msg.Provider
	if p.AuthMode != gcp.AuthModeWIFOIDC || p.HasCredentials || p.WifSubject != sub ||
		p.ImpersonateServiceAccount != controlSA || p.VmServiceAccountEmail != "" || p.LastCheckedAt == 0 {
		t.Fatalf("WIF 云账号字段异常：%v", p)
	}
	if created.Msg.Report == nil || !created.Msg.Report.Ok || created.Msg.Report.AuthMode != gcp.AuthModeWIFOIDC {
		t.Fatalf("CreateCloudProvider 报告异常：%v", created.Msg.Report)
	}
}

func assertWIFUpdateKeepOldAndRejectRotate(t *testing.T, cl apiv1connect.AdminServiceClient, aud, sub, controlSA string) {
	t.Helper()
	ctx := t.Context()
	_, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName:         "gcp-wif",
		ProjectId:          new("bad-proj"),
		ClusterTag:         new("broken-tag"),
		ValidateConnection: true,
	}))
	wantCode(t, "更新先探后写失败保旧", err, connect.CodeFailedPrecondition)
	if rep := extractReportDetail(err); rep == nil || rep.Ok {
		t.Fatalf("更新失败应附带诊断报告：%v", rep)
	}
	if strings.Contains(err.Error(), "gcp-secret-") {
		t.Fatalf("更新失败错误泄露了 Compute 令牌：%v", err)
	}
	kept, err := cl.GetCloudProvider(ctx, req(&apiv1.GetCloudProviderRequest{Name: "gcp-wif"}))
	if err != nil {
		t.Fatal(err)
	}
	if kept.Msg.Provider.ProjectId != "good-proj" || kept.Msg.Provider.ClusterTag != "prod-ci" || kept.Msg.Provider.LastError != "" {
		t.Fatalf("更新失败后原可用配置被污染：%v", kept.Msg.Provider)
	}

	updated, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName:         "gcp-wif",
		MaxInstances:       new(int32(9)),
		ValidateConnection: true,
	}))
	if err != nil {
		t.Fatalf("更新 WIF 账号失败：%v", err)
	}
	if updated.Msg.Provider.MaxInstances != 9 || updated.Msg.Provider.WifAudience != aud ||
		updated.Msg.Provider.ImpersonateServiceAccount != controlSA || updated.Msg.Provider.WifSubject != sub {
		t.Fatalf("更新后 WIF 控制面字段丢失：%v", updated.Msg.Provider)
	}
	_, err = cl.RotateCloudProviderCredentials(ctx, req(&apiv1.RotateCloudProviderCredentialsRequest{
		Name:            "gcp-wif",
		CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	wantCode(t, "WIF 账号拒绝私钥轮换", err, connect.CodeFailedPrecondition)
}

func TestRPC_CloudOIDCAndWIFPreWriteValidationAndRestart(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	const (
		publicURL = "https://kiln.example.com"
		aud       = "//iam.googleapis.com/projects/12345/locations/global/workloadIdentityPools/kiln/providers/kiln"
		sub       = "kiln:cloud:gcp:gcp-wif"
		controlSA = "kiln-control@good-proj.iam.gserviceaccount.com"
	)

	iss1 := oidc.New(db, oidc.Config{PublicURL: publicURL, MasterKey: testMasterKey})
	fakeGCP := newFakeAdminWIFGCP(t, iss1, aud, sub, controlSA)
	cl1 := newTestAdminWIFClient(t, db, publicURL, iss1, fakeGCP.srv)

	info0, err := cl1.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if info0.Msg.Info.Initialized || !info0.Msg.Info.HttpsReady || info0.Msg.Info.IssuerUri != publicURL+"/oidc" || info0.Msg.Info.JwksJson != "" {
		t.Fatalf("未初始化 OIDC 信息异常：%v", info0.Msg.Info)
	}

	info1, err := cl1.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !info1.Msg.Info.Initialized || info1.Msg.Info.ActiveKid == "" || !strings.Contains(info1.Msg.Info.JwksJson, info1.Msg.Info.ActiveKid) {
		t.Fatalf("ensure_key=true 后 OIDC 信息异常：%v", info1.Msg.Info)
	}

	assertWIFCreatePreWriteValidation(t, cl1, fakeGCP, aud, sub, controlSA)
	assertWIFUpdateKeepOldAndRejectRotate(t, cl1, aud, sub, controlSA)

	rot, err := cl1.RotateCloudOIDCKey(ctx, req(&apiv1.RotateCloudOIDCKeyRequest{}))
	if err != nil {
		t.Fatalf("RotateCloudOIDCKey 失败：%v", err)
	}
	if rot.Msg.Info.ActiveKid == info1.Msg.Info.ActiveKid || len(rot.Msg.Info.Keys) != 2 {
		t.Fatalf("轮换后应有新 active + 旧 retiring 共 2 把密钥：%v", rot.Msg.Info)
	}

	iss2 := oidc.New(db, oidc.Config{PublicURL: publicURL, MasterKey: testMasterKey})
	fakeGCP.issuer = iss2
	cl2 := newTestAdminWIFClient(t, db, publicURL, iss2, fakeGCP.srv)
	tested, err := cl2.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Name: "gcp-wif"}))
	if err != nil || !tested.Msg.Report.Ok {
		t.Fatalf("重启后 WIF TestCloudProvider 失败：resp=%v err=%v", tested, err)
	}
}

func testSAKeyJSON(t *testing.T, email, keyID string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	b, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "good-proj",
		"private_key_id": keyID,
		"private_key":    pemStr,
		"client_email":   email,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRPC_CloudProviderAuthModeSwitchingAndStrictFieldValidation(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	const (
		publicURL = "https://kiln.example.com"
		aud       = "//iam.googleapis.com/projects/12345/locations/global/workloadIdentityPools/kiln/providers/kiln"
		controlSA = "kiln-control@good-proj.iam.gserviceaccount.com"
	)

	iss := oidc.New(db, oidc.Config{PublicURL: publicURL, MasterKey: testMasterKey})
	fakeGCP := newFakeAdminWIFGCP(t, iss, aud, "kiln:cloud:gcp:gcp-switch", controlSA)
	cl := newTestAdminWIFClient(t, db, publicURL, iss, fakeGCP.srv)
	asStore := autoscale.NewStore(db, testMasterKey)

	saCreds := testSAKeyJSON(t, "legacy-sa@good-proj.iam.gserviceaccount.com", "key12345678")

	// 1. service_account_key 模式新建时携带 WIF 字段必须报错，绝不静默忽略。
	_, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:                      "gcp-switch",
		Kind:                      "gcp",
		ProjectId:                 "good-proj",
		WifAudience:               aud,
		ImpersonateServiceAccount: controlSA,
		CredentialsJson:           saCreds,
	}))
	wantCode(t, "SA 模式新建传入 WIF 字段", err, connect.CodeInvalidArgument)

	// 2. 正常创建 SA 密钥账号，随后漏传 auth_mode=wif_oidc 仅传 WIF 字段更新时必须拒绝而非静默吞掉参数。
	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-switch",
		Kind:            "gcp",
		ProjectId:       "good-proj",
		CredentialsJson: saCreds,
	}))
	if err != nil {
		t.Fatalf("创建 SA 云账号失败：%v", err)
	}
	provID := created.Msg.Provider.Id

	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:                        provID,
		WifAudience:               new(aud),
		ImpersonateServiceAccount: new(controlSA),
	}))
	wantCode(t, "SA 模式更新漏传 auth_mode 却传 WIF 字段", err, connect.CodeInvalidArgument)

	// 3. 显式从 service_account_key 切换到 wif_oidc：清空旧密文并更新 credentials_hint。
	toWIF, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:                        provID,
		AuthMode:                  new(gcp.AuthModeWIFOIDC),
		WifAudience:               new(aud),
		ImpersonateServiceAccount: new(controlSA),
	}))
	if err != nil {
		t.Fatalf("SA 切换至 WIF 失败：%v", err)
	}
	if toWIF.Msg.Provider.AuthMode != gcp.AuthModeWIFOIDC || toWIF.Msg.Provider.HasCredentials ||
		!strings.HasPrefix(toWIF.Msg.Provider.CredentialsHint, "wif:"+controlSA) {
		t.Fatalf("切至 WIF 后状态异常：%v", toWIF.Msg.Provider)
	}
	if raw, err := asStore.DecryptProviderCredentials(ctx, provID); err != nil || raw != nil {
		t.Fatalf("切至 WIF 后应清空密文，实际 (%q, %v)", raw, err)
	}

	// 4. 从 wif_oidc 切回 service_account_key：不提供新凭据必拒；提供新凭据则加密写入并清理旧 WIF 字段。
	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:       provID,
		AuthMode: new(gcp.AuthModeServiceAccountKey),
	}))
	wantCode(t, "WIF 切回 SA 缺少新凭据", err, connect.CodeInvalidArgument)

	saCreds2 := testSAKeyJSON(t, "new-sa@good-proj.iam.gserviceaccount.com", "key87654321")
	toSA, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:              provID,
		AuthMode:        new(gcp.AuthModeServiceAccountKey),
		CredentialsJson: saCreds2,
	}))
	if err != nil {
		t.Fatalf("WIF 切回 SA 失败：%v", err)
	}
	pSA := toSA.Msg.Provider
	if pSA.AuthMode != gcp.AuthModeServiceAccountKey || !pSA.HasCredentials ||
		pSA.WifAudience != "" || pSA.ImpersonateServiceAccount != "" || pSA.WifSubject != "" ||
		!strings.HasPrefix(pSA.CredentialsHint, "new-sa@good-proj.iam.gserviceaccount.com") {
		t.Fatalf("切回 SA 后状态异常：%v", pSA)
	}
	if raw, err := asStore.DecryptProviderCredentials(ctx, provID); err != nil || string(raw) != string(saCreds2) {
		t.Fatalf("切回 SA 后新凭据解密不符：err=%v", err)
	}
}

func TestRPC_RotateCloudOIDCKeyAuditSameTxAndRollback(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	const (
		publicURL = "https://kiln.example.com"
		aud       = "//iam.googleapis.com/projects/12345/locations/global/workloadIdentityPools/kiln/providers/kiln"
		controlSA = "kiln-control@good-proj.iam.gserviceaccount.com"
	)
	iss := oidc.New(db, oidc.Config{PublicURL: publicURL, MasterKey: testMasterKey})
	fakeGCP := newFakeAdminWIFGCP(t, iss, aud, "kiln:cloud:gcp:gcp-oidc-audit", controlSA)
	cl := newTestAdminWIFClient(t, db, publicURL, iss, fakeGCP.srv)

	initResp, err := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: true}))
	if err != nil {
		t.Fatal(err)
	}
	rotResp, err := cl.RotateCloudOIDCKey(ctx, req(&apiv1.RotateCloudOIDCKeyRequest{}))
	if err != nil {
		t.Fatalf("RotateCloudOIDCKey 失败：%v", err)
	}
	kidBeforeFail := rotResp.Msg.Info.ActiveKid
	if kidBeforeFail == initResp.Msg.Info.ActiveKid {
		t.Fatalf("正常轮换应切换 active_kid：%q", kidBeforeFail)
	}
	var auditDetail []byte
	if err := db.QueryRow(ctx, `SELECT detail FROM audit_log WHERE action='autoscaling.oidc.rotate' ORDER BY id DESC LIMIT 1`).Scan(&auditDetail); err != nil {
		t.Fatalf("轮换后应写入 autoscaling.oidc.rotate 审计日志：%v", err)
	}
	if !strings.Contains(string(auditDetail), kidBeforeFail) {
		t.Fatalf("审计日志缺少新 active_kid %q：%s", kidBeforeFail, auditDetail)
	}

	if _, err := db.Exec(ctx, `CREATE FUNCTION kiln_oidc_audit_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'kiln_oidc_audit_fail'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `CREATE TRIGGER kiln_oidc_audit_fail BEFORE INSERT ON audit_log FOR EACH ROW WHEN (NEW.action = 'autoscaling.oidc.rotate') EXECUTE FUNCTION kiln_oidc_audit_fail()`); err != nil {
		t.Fatal(err)
	}

	if _, err := cl.RotateCloudOIDCKey(ctx, req(&apiv1.RotateCloudOIDCKeyRequest{})); err == nil {
		t.Fatal("审计写入失败时 RotateCloudOIDCKey 应返回错误")
	}

	afterInfo, err := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if afterInfo.Msg.Info.ActiveKid != kidBeforeFail || len(afterInfo.Msg.Info.Keys) != 2 {
		t.Fatalf("审计失败回滚后 DB 密钥状态不应改变：want kid=%q len=2, got %+v", kidBeforeFail, afterInfo.Msg.Info)
	}

	tok, err := iss.SignToken(ctx, aud, "kiln:cloud:gcp:gcp-oidc-audit", time.Minute)
	if err != nil {
		t.Fatalf("回滚后 SignToken 失败：%v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("无效 JWT：%q", tok)
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hdrJSON), kidBeforeFail) {
		t.Fatalf("审计失败回滚后内存签名密钥应保持 %q，实际 header=%s", kidBeforeFail, hdrJSON)
	}
}
