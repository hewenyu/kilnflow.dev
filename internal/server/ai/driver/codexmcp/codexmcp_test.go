package codexmcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type fakeBrowserAuth struct {
	loggedIn bool
	login    string
	csrf     string
}

func (f *fakeBrowserAuth) AdminBrowserSession(*http.Request) (string, string, bool, error) {
	return f.login, f.csrf, f.loggedIn, nil
}

func (f *fakeBrowserAuth) LoginRedirectURL(next string) string {
	return "/login?next=" + url.QueryEscape(next)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestOAuth21PKCEAndCompatibilityAndStaticToken(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	db := store.New(pool)
	aiSvc := ai.New(ai.Config{PublicURL: "https://kiln.example.com"}, ai.Deps{
		DB: db, Outbox: outbox.NewWriter(false), Hub: notify.NewHub(),
	})
	auth := &fakeBrowserAuth{login: "alice", csrf: "csrf-123"}
	drv := New(Config{
		PublicURL:     "https://kiln.example.com",
		StaticToken:   "static-secret-token-123456",
		MasterKey:     bytes.Repeat([]byte{0x11}, secretbox.KeySize),
		AllowLoopback: true,
	}, Deps{DB: db, AI: aiSvc, Outbox: outbox.NewWriter(false), BrowserAuth: auth})
	aiSvc.RegisterDriver(drv)

	mux := http.NewServeMux()
	drv.RegisterRoutes(mux)

	for _, p := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/.well-known/openid-configuration",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d", p, rec.Code)
		}
	}

	redir := "http://[::1]:54321/callback"
	regBody := `{"client_name":"codex","redirect_uris":["` + redir + `"]}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp/oauth/register", strings.NewReader(regBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register failed: %d %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil {
		t.Fatal(err)
	}

	verifier := "correct-verifier-string-for-pkce-s256"
	challenge := pkceChallenge(verifier)
	authPath := "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(regResp.ClientID) +
		"&redirect_uri=" + url.QueryEscape(redir) + "&code_challenge=" + url.QueryEscape(challenge) +
		"&code_challenge_method=S256&state=st1"

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authPath, nil))
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated should redirect to login: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	auth.loggedIn = true
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authPath, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "授权接入 Kiln AI 审计") {
		t.Fatalf("authorize page failed: %d %s", rec.Code, rec.Body.String())
	}

	form := url.Values{
		"csrf":                  {"csrf-123"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redir},
		"state":                 {"st1"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"decision":              {"approve"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "/mcp/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, postReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize post failed: %d %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatal("missing authorization code")
	}

	badForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {"wrong-verifier"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.SetBasicAuth(regResp.ClientID, "")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong PKCE verifier must be rejected: %d %s", rec.Code, rec.Body.String())
	}

	goodForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	}
	goodReq := httptest.NewRequest(http.MethodPost, "/mcp/oauth/token", strings.NewReader(goodForm.Encode()))
	goodReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodReq.SetBasicAuth(regResp.ClientID, "")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, goodReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("token exchange with BasicAuth and omitted resource failed: %d %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}

	for _, tok := range []string{tokResp.AccessToken, "static-secret-token-123456"} {
		mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		mcpReq.Header.Set("Content-Type", "application/json")
		mcpReq.Header.Set("Authorization", "Bearer "+tok)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, mcpReq)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "acquire_review") || !strings.Contains(rec.Body.String(), "submit_review") {
			t.Fatalf("MCP tools/list failed for token: %d %s", rec.Code, rec.Body.String())
		}
	}

	badScope := authPath + "&scope=admin"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badScope, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported scope must be rejected: %d %s", rec.Code, rec.Body.String())
	}
}
