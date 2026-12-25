package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ai/review"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func signGitHubWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestCloudReviewShadowIsolation(t *testing.T) {
	cfg := "version: 1\nreview:\n  agent: codex\n  scheduling:\n    trigger: parallel\n    debounce_seconds: 0\n  required_platforms:\n    - {os: macos, arch: arm64}\n"
	e := newPortEnv(t, cfg, func(c *Config) {
		c.AICloudReview = true
	})
	p := &splitPort{portEnv: e}
	head := e.prHead(1)

	bgCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go e.s.ingest.Run(bgCtx)

	payload, err := json.Marshal(map[string]any{
		"action": "opened",
		"number": 1,
		"sender": map[string]any{"login": portOwner, "type": "User"},
		"installation": map[string]any{
			"id": e.fake.InstallationID,
		},
		"repository": map[string]any{
			"id":             portRepoID,
			"name":           "demo",
			"full_name":      portOwner + "/demo",
			"private":        true,
			"default_branch": "main",
			"owner":          map[string]any{"id": e.fake.AccountID, "login": portOwner},
		},
		"pull_request": map[string]any{
			"number": 1,
			"state":  "open",
			"head": map[string]any{
				"ref":  prBranch(1),
				"sha":  head,
				"repo": map[string]any{"id": portRepoID},
			},
			"base": map[string]any{
				"ref":  "main",
				"sha":  e.base,
				"repo": map[string]any{"id": portRepoID},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := send(t, http.MethodPost, e.url+"/webhook", bytes.NewReader(payload), map[string]string{
		"Content-Type":        "application/json",
		"X-GitHub-Event":      "pull_request",
		"X-GitHub-Delivery":   "del-shadow-1",
		"X-Hub-Signature-256": signGitHubWebhook(testWebhookSecret, payload),
	})
	if res.Code != http.StatusAccepted {
		t.Fatalf("webhook status = %d body=%s", res.Code, res.Body)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.count(`SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND pr_number=1`, portRepoID) > 0 &&
			e.count(`SELECT count(*) FROM ai_requests WHERE repo_id=$1 AND type='review'`, portRepoID) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := e.count(`SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND pr_number=1 AND state='ready'`, portRepoID); got != 1 {
		t.Fatalf("expected 1 ready shadow task, got %d", got)
	}

	// Create principal and complete shadow cloud review with issues_found.
	createBody := `{"subject":"shadow-dot","name":"Shadow Dot","allowed_repos":["` + portOwner + `/demo"],"environments":{"` + portOwner + `/demo":{"environment_id":"env_s","workdir":"/repo"}}}`
	cResp := send(t, http.MethodPost, e.url+"/mcp/admin/principals", strings.NewReader(createBody), map[string]string{
		"Authorization": "Bearer " + testAdminToken,
		"Content-Type":  "application/json",
	})
	if cResp.Code != http.StatusCreated {
		t.Fatalf("create principal failed: %d %s", cResp.Code, cResp.Body)
	}
	var pData map[string]any
	if err := json.Unmarshal([]byte(cResp.Body), &pData); err != nil {
		t.Fatal(err)
	}
	tok, ok := pData["token"].(string)
	if !ok {
		t.Fatalf("missing token in %v", pData)
	}

	callMCP := func(name string, args map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		r := send(t, http.MethodPost, e.url+"/mcp", bytes.NewReader(b), map[string]string{
			"Authorization": "Bearer " + tok,
			"Content-Type":  "application/json",
		})
		if r.Code != http.StatusOK {
			t.Fatalf("mcp %s HTTP %d: %s", name, r.Code, r.Body)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(r.Body), &out); err != nil {
			t.Fatal(err)
		}
		resMap, ok := out["result"].(map[string]any)
		if !ok {
			t.Fatalf("mcp %s error: %v", name, out)
		}
		sc, ok := resMap["structuredContent"].(map[string]any)
		if !ok {
			t.Fatalf("missing structuredContent in %v", resMap)
		}
		return sc
	}

	acq := callMCP("acquire_review", map[string]any{"acquire_ref": "shadow_wake"})
	snap, _ := acq["policy_snapshot"].(map[string]any)
	reqPol, _ := snap["requested"].(map[string]any)
	callMCP("sync_review_session", map[string]any{
		"attempt_id":         acq["attempt_id"],
		"epoch":              acq["epoch"],
		"correlation_id":     acq["correlation_id"],
		"session_id":         "sess_shadow",
		"declared_selection": reqPol,
		"evidence": []map[string]any{
			{"field": "model", "status": "verified", "observed_value": reqPol["model"]},
			{"field": "reasoning_effort", "status": "verified", "observed_value": reqPol["reasoning_effort"]},
			{"field": "service_tier", "status": "verified", "observed_value": reqPol["service_tier"]},
			{"field": "execution_mode", "status": "verified", "observed_value": reqPol["execution_mode"]},
		},
	})
	issuesReport := `{"verdict":"issues_found","summary":"shadow finding","scope":"1 file","findings":[{"title":"bug","severity":"high","evidence":"code_evidence","path":"f.txt","line":1,"scenario":"s","actual":"a","expected":"e","impact":"i","proof":"p","fix":"","body":""}],"checks":[],"unverified":[],"env_notes":[],"preexisting":[],"commands_run":[{"command":"go test","exit_code":0,"outcome":"passed","note":"ok"}]}`
	callMCP("submit_review", map[string]any{
		"attempt_id":        acq["attempt_id"],
		"epoch":             acq["epoch"],
		"scope_ref":         acq["scope_ref"],
		"policy_ref":        acq["policy_ref"],
		"session_id":        "sess_shadow",
		"reviewed_head_sha": head,
		"reviewed_base_sha": e.base,
		"compact_report":    issuesReport,
	})

	if got := e.count(`SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND pr_number=1 AND state='failed' AND state_reason='issues_found'`, portRepoID); got != 1 {
		t.Fatalf("expected shadow task failed/issues_found, got %d", got)
	}
	if got := e.count(`SELECT count(*) FROM ai_reviews`); got != 0 {
		t.Fatalf("shadow cloud review must not write ai_reviews, got %d", got)
	}
	e.s.outboxWorker.DeliverDue(t.Context())
	checks := e.fake.CheckRuns(head)
	for _, c := range checks {
		if strings.Contains(c.ExternalID, "cloud") || strings.Contains(c.Name, "Cloud") {
			t.Fatalf("shadow cloud review emitted GitHub check run: %+v", c)
		}
	}
	_ = p
	_ = io.Discard

	// Verify review.PRVerifications only reflects ai_requests (still pending/queued, NOT failed by shadow).
	vs, err := review.PRVerifications(t.Context(), e.s.db, portRepoID, 1, head, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.State == string(store.RunFailed) {
			t.Fatalf("shadow issues_found leaked into review.PRVerifications: %+v", v)
		}
	}
}

func TestCloudReviewBrowserOAuthAndCloudInstructions(t *testing.T) {
	cfg := "version: 1\nreview:\n  agent: codex\n  scheduling:\n    trigger: parallel\n    debounce_seconds: 0\n  required_platforms:\n    - {os: macos, arch: arm64}\n"
	e := newPortEnv(t, cfg, func(c *Config) {
		c.AICloudReview = true
	})
	verifyCloudInstructionsPrecedence(t, e)
	verifyBrowserOAuthConsentAndToken(t, e)
}

func verifyCloudInstructionsPrecedence(t *testing.T, e *portEnv) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, ".kiln/agent/review-cloud.md"), []byte("CLOUD_ONLY_RULES"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, ".kiln/agent/review.md"), []byte("ORCA_LEGACY_RULES"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.git("add", ".kiln/agent/review-cloud.md", ".kiln/agent/review.md")
	e.git("commit", "-m", "add review instructions")
	baseWithInst := e.git("rev-parse", "HEAD")
	head := e.prHead(2)

	bgCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go e.s.ingest.Run(bgCtx)

	payload, err := json.Marshal(map[string]any{
		"action": "opened", "number": 2,
		"sender":       map[string]any{"login": portOwner, "type": "User"},
		"installation": map[string]any{"id": e.fake.InstallationID},
		"repository": map[string]any{
			"id": portRepoID, "name": "demo", "full_name": portOwner + "/demo",
			"private": true, "default_branch": "main",
			"owner": map[string]any{"id": e.fake.AccountID, "login": portOwner},
		},
		"pull_request": map[string]any{
			"number": 2, "state": "open",
			"head": map[string]any{"ref": prBranch(2), "sha": head, "repo": map[string]any{"id": portRepoID}},
			"base": map[string]any{"ref": "main", "sha": baseWithInst, "repo": map[string]any{"id": portRepoID}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := send(t, http.MethodPost, e.url+"/webhook", bytes.NewReader(payload), map[string]string{
		"Content-Type":        "application/json",
		"X-GitHub-Event":      "pull_request",
		"X-GitHub-Delivery":   "del-cloud-inst-2",
		"X-Hub-Signature-256": signGitHubWebhook(testWebhookSecret, payload),
	}); res.Code != http.StatusAccepted {
		t.Fatalf("webhook status = %d body=%s", res.Code, res.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.count(`SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND pr_number=2`, portRepoID) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var gotInst string
	if err := e.s.db.QueryRow(t.Context(), `SELECT instructions FROM ai_cloud_tasks WHERE repo_id=$1 AND pr_number=2`, portRepoID).Scan(&gotInst); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotInst, "CLOUD_ONLY_RULES") || strings.Contains(gotInst, "ORCA_LEGACY_RULES") {
		t.Fatalf("expected review-cloud.md precedence, got %q", gotInst)
	}
}

func doBrowserOAuthReq(t *testing.T, noRedir *http.Client, method, target, ct, body, cookie string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, target, r)
	if err != nil {
		t.Fatal(err)
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := noRedir.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func verifyBrowserOAuthConsentAndToken(t *testing.T, e *portEnv) {
	t.Helper()
	cBody := `{"subject":"browser-dot","name":"Browser Dot","allowed_repos":["` + portOwner + `/demo"],"environments":{"` + portOwner + `/demo":{"environment_id":"env_b","workdir":"/repo"}}}`
	if cResp := send(t, http.MethodPost, e.url+"/mcp/admin/principals", strings.NewReader(cBody), map[string]string{
		"Authorization": "Bearer " + testAdminToken,
		"Content-Type":  "application/json",
	}); cResp.Code != http.StatusCreated {
		t.Fatalf("create principal failed: %d %s", cResp.Code, cResp.Body)
	}

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	metaResp := doBrowserOAuthReq(t, noRedir, http.MethodGet, e.url+"/.well-known/oauth-protected-resource/mcp", "", "", "")
	metaResp.Body.Close()
	if metaResp.StatusCode != http.StatusOK {
		t.Fatalf("path-aware PRM status = %d", metaResp.StatusCode)
	}

	regResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/mcp/oauth/register", "application/json", `{"client_name":"ChatGPT Dot","redirect_uris":["https://dot.example/oauth/cb"]}`, "")
	var regData map[string]any
	_ = json.NewDecoder(regResp.Body).Decode(&regData)
	regResp.Body.Close()
	clientID, _ := regData["client_id"].(string)
	if clientID == "" {
		t.Fatalf("register failed: %v", regData)
	}

	verifier := "browser-pkce-verifier-0123456789abcdefghijk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authQuery := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://dot.example/oauth/cb"},
		"resource":              {e.s.cfg.PublicURL + "/mcp"},
		"response_type":         {"code"},
		"scope":                 {"mcp:review"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-browser"},
	}.Encode()

	unauth := doBrowserOAuthReq(t, noRedir, http.MethodGet, e.url+"/mcp/oauth/authorize?"+authQuery, "", "", "")
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusSeeOther || !strings.HasPrefix(unauth.Header.Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated authorize should redirect to /login, got %d %q", unauth.StatusCode, unauth.Header.Get("Location"))
	}

	loginForm := url.Values{"token": {testAdminToken}, "next": {"/mcp/oauth/authorize?" + authQuery}}.Encode()
	loginResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/login", "application/x-www-form-urlencoded", loginForm, "")
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login failed: %d %q", loginResp.StatusCode, loginResp.Header.Get("Location"))
	}
	var sessionCookie string
	for _, c := range loginResp.Cookies() {
		if c.Name == "kiln_session" {
			sessionCookie = c.Name + "=" + c.Value
		}
	}
	if sessionCookie == "" {
		t.Fatal("missing kiln_session cookie after login")
	}

	consentResp := doBrowserOAuthReq(t, noRedir, http.MethodGet, e.url+"/mcp/oauth/authorize?"+authQuery, "", "", sessionCookie)
	consentBodyBytes, _ := io.ReadAll(consentResp.Body)
	consentResp.Body.Close()
	consentHTML := string(consentBodyBytes)
	if consentResp.StatusCode != http.StatusOK || !strings.Contains(consentHTML, "browser-dot") || !strings.Contains(consentHTML, "ChatGPT Dot") {
		t.Fatalf("unexpected consent page: %d %s", consentResp.StatusCode, consentHTML)
	}
	csrfMatch := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(consentHTML)
	if len(csrfMatch) != 2 {
		t.Fatalf("missing csrf input in consent HTML: %s", consentHTML)
	}
	verifyOAuthConsentDecisionsAndMCPCall(t, e, noRedir, clientID, challenge, verifier, sessionCookie, csrfMatch[1])
}

func verifyOAuthConsentDecisionsAndMCPCall(t *testing.T, e *portEnv, noRedir *http.Client, clientID, challenge, verifier, sessionCookie, csrf string) {
	t.Helper()
	badCSRF := url.Values{
		"client_id": {clientID}, "redirect_uri": {"https://dot.example/oauth/cb"},
		"resource": {e.s.cfg.PublicURL + "/mcp"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "state": {"st-browser"}, "subject": {"browser-dot"},
		"decision": {"approve"}, "csrf": {"wrong"},
	}.Encode()
	badCSRFResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/mcp/oauth/authorize", "application/x-www-form-urlencoded", badCSRF, sessionCookie)
	badCSRFResp.Body.Close()
	if badCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad CSRF, got %d", badCSRFResp.StatusCode)
	}

	denyForm := url.Values{
		"client_id": {clientID}, "redirect_uri": {"https://dot.example/oauth/cb"},
		"resource": {e.s.cfg.PublicURL + "/mcp"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "state": {"st-browser"}, "decision": {"deny"}, "csrf": {csrf},
	}.Encode()
	denyResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/mcp/oauth/authorize", "application/x-www-form-urlencoded", denyForm, sessionCookie)
	denyResp.Body.Close()
	denyLoc, err := url.Parse(denyResp.Header.Get("Location"))
	if err != nil || denyResp.StatusCode != http.StatusFound || denyLoc.Query().Get("error") != "access_denied" || denyLoc.Query().Get("iss") != e.s.cfg.PublicURL {
		t.Fatalf("unexpected deny redirect: %d %q %v", denyResp.StatusCode, denyResp.Header.Get("Location"), err)
	}

	approveForm := url.Values{
		"client_id": {clientID}, "redirect_uri": {"https://dot.example/oauth/cb"},
		"resource": {e.s.cfg.PublicURL + "/mcp"}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "state": {"st-browser"}, "scope": {"mcp:review"},
		"subject": {"browser-dot"}, "decision": {"approve"}, "csrf": {csrf},
	}.Encode()
	appResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/mcp/oauth/authorize", "application/x-www-form-urlencoded", approveForm, sessionCookie)
	appResp.Body.Close()
	appLoc, err := url.Parse(appResp.Header.Get("Location"))
	if err != nil || appResp.StatusCode != http.StatusFound || appLoc.Query().Get("code") == "" || appLoc.Query().Get("iss") != e.s.cfg.PublicURL {
		t.Fatalf("unexpected approve redirect: %d %q %v", appResp.StatusCode, appResp.Header.Get("Location"), err)
	}

	tokForm := url.Values{
		"grant_type": {"authorization_code"}, "code": {appLoc.Query().Get("code")},
		"client_id": {clientID}, "redirect_uri": {"https://dot.example/oauth/cb"},
		"resource": {e.s.cfg.PublicURL + "/mcp"}, "code_verifier": {verifier},
	}.Encode()
	tokResp := doBrowserOAuthReq(t, noRedir, http.MethodPost, e.url+"/mcp/oauth/token", "application/x-www-form-urlencoded", tokForm, "")
	var tokData map[string]any
	_ = json.NewDecoder(tokResp.Body).Decode(&tokData)
	tokResp.Body.Close()
	accessTok, _ := tokData["access_token"].(string)
	if tokResp.StatusCode != http.StatusOK || accessTok == "" {
		t.Fatalf("token exchange failed: %d %v", tokResp.StatusCode, tokData)
	}

	rpcRes := send(t, http.MethodPost, e.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`), map[string]string{
		"Authorization": "Bearer " + accessTok,
		"Content-Type":  "application/json",
	})
	if rpcRes.Code != http.StatusOK || !strings.Contains(rpcRes.Body, "acquire_review") {
		t.Fatalf("mcp tools/list with browser OAuth token failed: %d %s", rpcRes.Code, rpcRes.Body)
	}
}
