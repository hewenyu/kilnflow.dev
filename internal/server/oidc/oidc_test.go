package oidc

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func testMasterKey(seed byte) []byte {
	k := make([]byte, secretbox.KeySize)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func jwkToRSAPublicKey(t *testing.T, jwk PublicJWK) *rsa.PublicKey {
	t.Helper()
	if jwk.Kty != "RSA" || jwk.Alg != "RS256" || jwk.Use != "sig" {
		t.Fatalf("非法 JWK 元数据：%+v", jwk)
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(jwk.N)
	if err != nil {
		t.Fatalf("解码 JWK.n 失败：%v", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(jwk.E)
	if err != nil {
		t.Fatalf("解码 JWK.e 失败：%v", err)
	}
	e := 0
	for _, b := range eBytes {
		e = (e << 8) | int(b)
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(nBytes),
		E: e,
	}
}

func verifyOIDCJWT(t *testing.T, rawJWT string, jwks JWKS, wantIss, wantAud, wantSub string) (jwtHeader, idTokenClaims) {
	t.Helper()
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT 段数 = %d，期望 3", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("解码 JWT header 失败：%v", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("解析 JWT header 失败：%v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" || hdr.Kid == "" {
		t.Fatalf("JWT header 异常：%+v", hdr)
	}

	var matched *PublicJWK
	for i := range jwks.Keys {
		if jwks.Keys[i].Kid == hdr.Kid {
			matched = &jwks.Keys[i]
			break
		}
	}
	if matched == nil {
		t.Fatalf("JWKS 中找不到 kid=%q", hdr.Kid)
	}
	pub := jwkToRSAPublicKey(t, *matched)
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("解码 JWT 签名失败：%v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("RS256 签名验证失败：%v", err)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("解码 JWT claims 失败：%v", err)
	}
	var claims idTokenClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("解析 JWT claims 失败：%v", err)
	}
	if claims.Iss != wantIss || claims.Aud != wantAud || claims.Sub != wantSub || claims.Jti == "" {
		t.Fatalf("JWT claims 异常：%+v（期望 iss=%q aud=%q sub=%q）", claims, wantIss, wantAud, wantSub)
	}
	if claims.Exp <= claims.Iat {
		t.Fatalf("JWT exp=%d 必须晚于 iat=%d", claims.Exp, claims.Iat)
	}
	return hdr, claims
}

func TestIssuerUninitializedReturns404AndEnvelopeEncryption(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	iss := New(db, Config{
		PublicURL: "https://kiln.example.com/",
		MasterKey: testMasterKey(1),
	})
	mux := http.NewServeMux()
	iss.Register(mux)

	for _, p := range []string{"/oidc/.well-known/openid-configuration", "/oidc/jwks.json"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("未初始化密钥时 GET %s = %d，期望 404", p, rec.Code)
		}
	}

	// 并发 EnsureActiveKey 只应生成一把 active 密钥。
	const workers = 6
	kids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Go(func() {
			<-start
			meta, err := iss.EnsureActiveKey(ctx)
			errs[i] = err
			if meta != nil {
				kids[i] = meta.Kid
			}
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发 EnsureActiveKey[%d] 失败：%v", i, err)
		}
		if kids[i] == "" || kids[i] != kids[0] {
			t.Fatalf("并发 EnsureActiveKey 产生不一致 kid：%v", kids)
		}
	}

	// 验证数据库中私钥已加密且受 AAD 保护。
	var ct, dek []byte
	if err := db.QueryRow(ctx, `SELECT private_key_ct, private_key_dek FROM oidc_signing_keys WHERE kid=$1`, kids[0]).Scan(&ct, &dek); err != nil {
		t.Fatal(err)
	}
	if len(ct) == 0 || len(dek) == 0 || bytes.Contains(ct, []byte("PRIVATE KEY")) {
		t.Fatal("数据库私钥未正确信封加密")
	}
	if _, err := secretbox.Open(testMasterKey(1), keyAAD("other-kid"), secretbox.Sealed{Ciphertext: ct, WrappedDEK: dek}); err == nil {
		t.Fatal("修改 kid AAD 应导致私钥解密失败")
	}
	wrongKeyIssuer := New(db, Config{PublicURL: "https://kiln.example.com", MasterKey: testMasterKey(99)})
	if _, err := wrongKeyIssuer.EnsureActiveKey(ctx); err == nil {
		t.Fatal("错误 KILN_MASTER_KEY 不应解密成功")
	}

	// 初始化后 Discovery 与 JWKS 返回 200 及标准字段。
	recDisc := httptest.NewRecorder()
	mux.ServeHTTP(recDisc, httptest.NewRequest(http.MethodGet, "/oidc/.well-known/openid-configuration", nil))
	if recDisc.Code != http.StatusOK {
		t.Fatalf("Discovery status = %d", recDisc.Code)
	}
	if cc := recDisc.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=") {
		t.Fatalf("Discovery Cache-Control 异常：%q", cc)
	}
	var disc DiscoveryDocument
	if err := json.Unmarshal(recDisc.Body.Bytes(), &disc); err != nil {
		t.Fatalf("解析 Discovery 失败：%v", err)
	}
	if disc.Issuer != "https://kiln.example.com/oidc" ||
		disc.JWKSURI != "https://kiln.example.com/oidc/jwks.json" ||
		len(disc.IDTokenSigningAlgValuesSupported) != 1 || disc.IDTokenSigningAlgValuesSupported[0] != "RS256" ||
		len(disc.ResponseTypesSupported) != 1 || disc.ResponseTypesSupported[0] != "id_token" ||
		len(disc.SubjectTypesSupported) != 1 || disc.SubjectTypesSupported[0] != "public" {
		t.Fatalf("Discovery 文档不符：%+v", disc)
	}

	recJWKS := httptest.NewRecorder()
	mux.ServeHTTP(recJWKS, httptest.NewRequest(http.MethodGet, "/oidc/jwks.json", nil))
	if recJWKS.Code != http.StatusOK {
		t.Fatalf("JWKS status = %d", recJWKS.Code)
	}
	var jwks JWKS
	if err := json.Unmarshal(recJWKS.Body.Bytes(), &jwks); err != nil {
		t.Fatalf("解析 JWKS 失败：%v", err)
	}
	if len(jwks.Keys) != 1 || jwks.Keys[0].Kid != kids[0] {
		t.Fatalf("JWKS = %+v，期望仅含 kid=%q", jwks, kids[0])
	}
}

func TestIssuerHTTPSRequirementAndExplicitHTTP(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	prodHTTP := New(db, Config{
		PublicURL: "http://kiln.example.com",
		MasterKey: testMasterKey(2),
	})
	if _, err := prodHTTP.SignToken(ctx, "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k", "kiln:cloud:gcp:prod", 5*time.Minute); !errors.Is(err, ErrInsecureIssuer) {
		t.Fatalf("生产模式非 HTTPS 应返回 ErrInsecureIssuer，实际 %v", err)
	}
	if _, err := prodHTTP.EnsureActiveKey(ctx); err != nil {
		t.Fatalf("EnsureActiveKey 失败：%v", err)
	}
	prodMux := http.NewServeMux()
	prodHTTP.Register(prodMux)
	prodDisc := httptest.NewRecorder()
	prodMux.ServeHTTP(prodDisc, httptest.NewRequest(http.MethodGet, "/oidc/.well-known/openid-configuration", nil))
	if prodDisc.Code != http.StatusNotFound {
		t.Fatalf("生产模式非 HTTPS 即使已初始化密钥 Discovery 也应返回 404，实际 %d", prodDisc.Code)
	}

	testHTTP := New(db, Config{
		PublicURL:         "http://127.0.0.1:8080",
		MasterKey:         testMasterKey(2),
		AllowInsecureHTTP: true,
	})
	testMux := http.NewServeMux()
	testHTTP.Register(testMux)
	testDisc := httptest.NewRecorder()
	testMux.ServeHTTP(testDisc, httptest.NewRequest(http.MethodGet, "/oidc/.well-known/openid-configuration", nil))
	if testDisc.Code != http.StatusOK {
		t.Fatalf("显式允许 HTTP 时 Discovery 应返回 200，实际 %d", testDisc.Code)
	}
	tok, err := testHTTP.SignToken(ctx, "aud-1", "sub-1", 5*time.Minute)
	if err != nil {
		t.Fatalf("显式允许 HTTP 时 SignToken 失败：%v", err)
	}
	exported, err := testHTTP.ExportJWKSJSON(ctx)
	if err != nil {
		t.Fatalf("ExportJWKSJSON 失败：%v", err)
	}
	var jwks JWKS
	if err := json.Unmarshal(exported, &jwks); err != nil {
		t.Fatal(err)
	}
	verifyOIDCJWT(t, tok, jwks, "http://127.0.0.1:8080/oidc", "aud-1", "sub-1")
}

func TestIssuerRotationOverlapRestartAndExpiry(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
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

	mk := testMasterKey(7)
	newIssuer := func() *Issuer {
		return New(db, Config{
			PublicURL:    "https://ci.kilnflow.dev",
			MasterKey:    mk,
			RetireWindow: 2 * time.Hour,
			Now:          nowFn,
		})
	}

	iss1 := newIssuer()
	aud := "//iam.googleapis.com/projects/123456/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
	sub := "kiln:cloud:gcp:prod"

	tok1, err := iss1.SignToken(ctx, aud, sub, 5*time.Minute)
	if err != nil {
		t.Fatalf("首次 SignToken 失败：%v", err)
	}
	st1, err := iss1.Status(ctx)
	if err != nil || !st1.Initialized || st1.ActiveKid == "" {
		t.Fatalf("Status 异常：%+v err=%v", st1, err)
	}

	// 模拟进程重启：新建 Issuer 不生成新密钥，直接读回数据库加密私钥并能签发可验签的 JWT。
	issRestarted := newIssuer()
	tokAfterRestart, err := issRestarted.SignToken(ctx, aud, sub, 5*time.Minute)
	if err != nil {
		t.Fatalf("重启后 SignToken 失败：%v", err)
	}
	exported1, err := issRestarted.ExportJWKSJSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var jwks1 JWKS
	if err := json.Unmarshal(exported1, &jwks1); err != nil {
		t.Fatal(err)
	}
	hdrRestart, _ := verifyOIDCJWT(t, tokAfterRestart, jwks1, "https://ci.kilnflow.dev/oidc", aud, sub)
	if hdrRestart.Kid != st1.ActiveKid {
		t.Fatalf("重启后应复用原 kid=%q，实际 %q", st1.ActiveKid, hdrRestart.Kid)
	}

	// 轮换密钥：新 key 变 active，旧 key 变 retiring，JWKS 同时包含两把公钥，新旧 JWT 均可通过当前 JWKS 验签。
	advance(10 * time.Minute)
	meta2, err := issRestarted.RotateKey(ctx)
	if err != nil {
		t.Fatalf("RotateKey 失败：%v", err)
	}
	if meta2.Kid == st1.ActiveKid {
		t.Fatal("轮换后应生成新的 kid")
	}
	var retiringCT, retiringDEK []byte
	if err := db.QueryRow(ctx, `SELECT private_key_ct, private_key_dek FROM oidc_signing_keys WHERE kid=$1`, st1.ActiveKid).Scan(&retiringCT, &retiringDEK); err != nil {
		t.Fatal(err)
	}
	if len(retiringCT) != 0 || len(retiringDEK) != 0 {
		t.Fatalf("轮换后 retiring 密钥应已清空私钥密文：ct=%d dek=%d", len(retiringCT), len(retiringDEK))
	}
	tok2, err := issRestarted.SignToken(ctx, aud, sub, 5*time.Minute)
	if err != nil {
		t.Fatalf("轮换后 SignToken 失败：%v", err)
	}

	mux := http.NewServeMux()
	issRestarted.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oidc/jwks.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("轮换重叠期 JWKS status = %d", rec.Code)
	}
	var jwksOverlap JWKS
	if err := json.Unmarshal(rec.Body.Bytes(), &jwksOverlap); err != nil {
		t.Fatal(err)
	}
	if len(jwksOverlap.Keys) != 2 || jwksOverlap.Keys[0].Kid != meta2.Kid || jwksOverlap.Keys[1].Kid != st1.ActiveKid {
		t.Fatalf("重叠期 JWKS 应含新旧两把公钥且 active 在前：%+v", jwksOverlap.Keys)
	}
	verifyOIDCJWT(t, tok1, jwksOverlap, "https://ci.kilnflow.dev/oidc", aud, sub)
	hdr2, _ := verifyOIDCJWT(t, tok2, jwksOverlap, "https://ci.kilnflow.dev/oidc", aud, sub)
	if hdr2.Kid != meta2.Kid {
		t.Fatalf("轮换后应使用新 kid=%q 签名，实际 %q", meta2.Kid, hdr2.Kid)
	}

	// 超过重叠窗口后，JWKS 不再暴露旧公钥，RetireExpiredKeys 将其状态归为 retired。
	advance(2*time.Hour + time.Minute)
	recAfter := httptest.NewRecorder()
	mux.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/oidc/jwks.json", nil))
	var jwksAfter JWKS
	if err := json.Unmarshal(recAfter.Body.Bytes(), &jwksAfter); err != nil {
		t.Fatal(err)
	}
	if len(jwksAfter.Keys) != 1 || jwksAfter.Keys[0].Kid != meta2.Kid {
		t.Fatalf("窗口过期后 JWKS 应仅含新公钥，实际 %+v", jwksAfter.Keys)
	}
	retiredCount, err := issRestarted.RetireExpiredKeys(ctx)
	if err != nil || retiredCount != 1 {
		t.Fatalf("RetireExpiredKeys = (%d, %v)，期望 (1, nil)", retiredCount, err)
	}
	stFinal, err := issRestarted.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var oldState KeyState
	for _, k := range stFinal.Keys {
		if k.Kid == st1.ActiveKid {
			oldState = k.State
		}
	}
	if oldState != KeyStateRetired {
		t.Fatalf("过期旧密钥状态 = %q，期望 retired", oldState)
	}
}

func TestIssuerStatusReflectsExpiredKeyAndPurge(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	iss := New(db, Config{
		PublicURL:    "https://ci.kilnflow.dev",
		MasterKey:    testMasterKey(11),
		RetireWindow: time.Hour,
		Now:          nowFn,
	})
	first, err := iss.EnsureActiveKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iss.RotateKey(ctx); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	now = now.Add(time.Hour + time.Second)
	mu.Unlock()

	st, err := iss.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seen KeyState
	for _, k := range st.Keys {
		if k.Kid == first.Kid {
			seen = k.State
		}
	}
	if seen != KeyStateRetired {
		t.Fatalf("超过 expires_at 后 Status 应反映 retired，实际 %q", seen)
	}

	beforeCutoff := nowFn().Add(-10 * time.Minute)
	purged, err := iss.Purge(ctx, beforeCutoff)
	if err != nil || purged["oidc_retired_keys"] != 1 || purged["oidc_deleted_keys"] != 0 {
		t.Fatalf("未过 cutoff 时 Purge 应仅归档不删除：(%+v, %v)", purged, err)
	}
	var ct, dek []byte
	if err := db.QueryRow(ctx, `SELECT private_key_ct, private_key_dek FROM oidc_signing_keys WHERE kid=$1 AND state='retired'`, first.Kid).Scan(&ct, &dek); err != nil {
		t.Fatalf("未过 cutoff 时 retired 行应保留：%v", err)
	}
	if len(ct) != 0 || len(dek) != 0 {
		t.Fatalf("retired 行私钥密文应为空：ct=%d dek=%d", len(ct), len(dek))
	}
	if again, err := iss.Purge(ctx, beforeCutoff); err != nil || len(again) != 0 {
		t.Fatalf("重复 Purge（未过 cutoff）= (%+v, %v)，期望空结果", again, err)
	}

	deleted, err := iss.Purge(ctx, nowFn().Add(time.Minute))
	if err != nil || deleted["oidc_deleted_keys"] != 1 || deleted["oidc_retired_keys"] != 0 {
		t.Fatalf("超过 cutoff 后 Purge 应物理删除 1 条 retired 密钥：(%+v, %v)", deleted, err)
	}
	var left int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM oidc_signing_keys WHERE kid=$1`, first.Kid).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("物理删除后数据库不应残留旧 kid=%s，实际 %d", first.Kid, left)
	}
	if again, err := iss.Purge(ctx, nowFn().Add(time.Minute)); err != nil || len(again) != 0 {
		t.Fatalf("再次 Purge = (%+v, %v)，期望空结果", again, err)
	}
}

func TestIssuerPublicEndpointsCacheInvalidationAndRateLimit(t *testing.T) {
	t.Parallel()
	db := store.New(pgtest.Pool(t))
	ctx := t.Context()

	var mu sync.Mutex
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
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

	iss := New(db, Config{
		PublicURL:    "https://ci.kilnflow.dev",
		MasterKey:    testMasterKey(17),
		RetireWindow: time.Hour,
		Now:          nowFn,
	})
	mux := http.NewServeMux()
	iss.Register(mux)

	first, err := iss.EnsureActiveKey(ctx)
	if err != nil {
		t.Fatal(err)
	}

	getJSON := func(path string) (int, []byte) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.Bytes()
	}

	if code, body := getJSON(jwksPath); code != http.StatusOK || !strings.Contains(string(body), first.Kid) {
		t.Fatalf("首次 JWKS = (%d, %s)，期望 200 且含 %s", code, body, first.Kid)
	}
	if code, _ := getJSON(discoveryPath); code != http.StatusOK {
		t.Fatalf("首次 Discovery = %d，期望 200", code)
	}

	// 直接改动数据库，在 30s TTL 内仍命中内存缓存而不穿透数据库。
	if _, err := db.Exec(ctx, `UPDATE oidc_signing_keys SET state='retired' WHERE kid=$1`, first.Kid); err != nil {
		t.Fatal(err)
	}
	if code, body := getJSON(jwksPath); code != http.StatusOK || !strings.Contains(string(body), first.Kid) {
		t.Fatalf("TTL 内应命中缓存：status=%d body=%s", code, body)
	}
	if code, _ := getJSON(discoveryPath); code != http.StatusOK {
		t.Fatalf("TTL 内 Discovery 应命中缓存：status=%d", code)
	}

	// 超过 30s TTL 后缓存失效并回源数据库。
	advance(publicCacheTTL + time.Second)
	if code, _ := getJSON(jwksPath); code != http.StatusNotFound {
		t.Fatalf("TTL 过期后应回源并返 404，实际 %d", code)
	}

	// 恢复 active 并用 RotateKey 验证写库成功后立即失效缓存（无需等 30s）。
	if _, err := db.Exec(ctx, `UPDATE oidc_signing_keys SET state='active' WHERE kid=$1`, first.Kid); err != nil {
		t.Fatal(err)
	}
	iss.mu.Lock()
	iss.active = nil
	iss.mu.Unlock()
	if _, err := iss.EnsureActiveKey(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := getJSON(jwksPath); code != http.StatusOK || !strings.Contains(string(body), first.Kid) {
		t.Fatalf("EnsureActiveKey 应立即刷新缓存：status=%d body=%s", code, body)
	}
	second, err := iss.RotateKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	code, body := getJSON(jwksPath)
	if code != http.StatusOK || !strings.Contains(string(body), second.Kid) || !strings.Contains(string(body), first.Kid) {
		t.Fatalf("RotateKey 后应立即返回新旧两把公钥：status=%d body=%s", code, body)
	}

	// 突发放量触发限流返回 429，时钟推进补充令牌后恢复 200。
	advance(5 * time.Second)
	got429 := false
	for range publicRateLimitBurst + 10 {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		if rec.Code == http.StatusTooManyRequests {
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("429 响应应携带 Retry-After 头")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("超过突发配额应触发 429 限流")
	}
	advance(time.Second)
	if code, _ := getJSON(discoveryPath); code != http.StatusOK {
		t.Fatalf("令牌补充后应恢复 200，实际 %d", code)
	}
}
