package fakecloudbuild_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakecloudbuild"
)

func sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signing := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestTokenEndpointChecksAssertion(t *testing.T) {
	t.Parallel()
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	claims := func(aud string) map[string]any {
		return map[string]any{
			"iss": fakecloudbuild.Email, "aud": aud, "scope": "https://www.googleapis.com/auth/cloud-platform",
			"iat": now, "exp": now + 600,
		}
	}
	own := ownKey(t, f)
	if code := requestToken(t, f, sign(t, own, claims(f.TokenURL))); code != http.StatusOK {
		t.Fatalf("合格的 assertion：HTTP %d", code)
	}
	for name, assertion := range map[string]string{
		"别的密钥签名":      sign(t, other, claims(f.TokenURL)),
		"不是 JWT":      "abc",
		"aud 是密钥里的地址": sign(t, own, claims(fakecloudbuild.KeyTokenURI)),
	} {
		if code := requestToken(t, f, assertion); code != http.StatusBadRequest {
			t.Errorf("%s：HTTP %d，期望 400", name, code)
		}
	}
	if len(f.Tokens()) != 1 {
		t.Fatal("只应为合格的 assertion 签发 token")
	}
}

func ownKey(t *testing.T, f *fakecloudbuild.Server) *rsa.PrivateKey {
	t.Helper()
	var k struct {
		PrivateKey string `json:"private_key"`
	}
	if err := json.Unmarshal(f.KeyJSON(), &k); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(k.PrivateKey))
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	rk, ok := key.(*rsa.PrivateKey)
	if !ok {
		t.Fatal("不是 RSA 密钥")
	}
	return rk
}

func requestToken(t *testing.T, f *fakecloudbuild.Server, assertion string) int {
	t.Helper()
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestAPIRequiresToken(t *testing.T) {
	t.Parallel()
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.URL+"/v1/projects/p/locations/l/builds/x", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("HTTP %d，期望 401", resp.StatusCode)
	}
}
