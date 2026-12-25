package cloudreview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/db"
	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const (
	testAdminTok  = "admin-secret-token-0123456789"
	testWebhookS1 = "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	testWebhookS2 = "whsec_ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="
	testHeadSHA1  = "1111111111111111111111111111111111111111"
	testHeadSHA2  = "2222222222222222222222222222222222222222"
	testHeadSHA3  = "3333333333333333333333333333333333333333"
	testBaseSHA1  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBaseSHA2  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeCIProvider struct {
	mu   sync.Mutex
	snap *CISnapshot
}

func (f *fakeCIProvider) Set(s *CISnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = s
}

func (f *fakeCIProvider) Snapshot(_ context.Context, _ int64, _ int, _, _ string) (*CISnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snap == nil {
		return nil, nil
	}
	cp := *f.snap
	cp.Checks = append([]CICheck(nil), f.snap.Checks...)
	cp.Required = append([]string(nil), f.snap.Required...)
	return &cp, nil
}

type receivedEvent struct {
	headers http.Header
	body    []byte
}

type fakeCallback struct {
	mu     sync.Mutex
	srv    *httptest.Server
	status int
	events []receivedEvent
	subs   map[string]*mcp.Receiver
}

func newFakeCallback(t *testing.T, clock *fakeClock) *fakeCallback {
	t.Helper()
	fc := &fakeCallback{status: http.StatusOK, subs: map[string]*mcp.Receiver{}}
	fc.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(body, &probe) == nil && probe.Type == "verification" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": probe.Challenge})
			return
		}
		fc.mu.Lock()
		fc.events = append(fc.events, receivedEvent{headers: r.Header.Clone(), body: body})
		st := fc.status
		fc.mu.Unlock()
		w.WriteHeader(st)
	}))
	fc.srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	t.Cleanup(fc.srv.Close)
	_ = clock
	return fc
}

func (fc *fakeCallback) SetStatus(code int) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.status = code
}

func (fc *fakeCallback) Events() []receivedEvent {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	out := make([]receivedEvent, len(fc.events))
	copy(out, fc.events)
	return out
}

func (fc *fakeCallback) ClearEvents() {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.events = nil
}

type harness struct {
	t     *testing.T
	db    *store.DB
	clock *fakeClock
	ci    *fakeCIProvider
	cb    *fakeCallback
	svc   *Service
	srv   *httptest.Server
	cfg   Config
}

func newHarness(t *testing.T, enableUpload bool) *harness {
	t.Helper()
	pool, err := db.Open(t.Context(), pgtest.URL(t))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(pool.Close)
	sdb := store.New(pool)
	clock := newFakeClock()
	ci := &fakeCIProvider{}
	cb := newFakeCallback(t, clock)
	cfg := Config{
		MasterKey:          testMasterKey,
		AdminToken:         testAdminTok,
		EnableDirectUpload: enableUpload,
		SweepInterval:      time.Hour,
		SubscriptionTTL:    7 * 24 * time.Hour,
		VerifyCacheTTL:     6 * time.Hour,
		RenewalLead:        24 * time.Hour,
		RenotifyInterval:   2 * time.Minute,
		UploadTTL:          0,
		UploadMaxBytes:     256 << 10,
		UploadMaxPuts:      1,
	}
	var h *harness
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg.PublicURL = srv.URL
	svc := New(cfg, Deps{
		DB:            sdb,
		CI:            ci,
		Log:           slog.New(slog.DiscardHandler),
		WebhookClient: cb.srv.Client(),
		Now:           clock.Now,
	})
	svc.RegisterRoutes(mux)
	h = &harness{t: t, db: sdb, clock: clock, ci: ci, cb: cb, svc: svc, srv: srv, cfg: cfg}
	return h
}

func (h *harness) createPrincipal(subject string, allowedRepos []string, envs map[string]EnvBinding) (int64, string) {
	h.t.Helper()
	id, tok, err := h.svc.CreatePrincipal(h.t.Context(), subject, subject, allowedRepos, envs)
	if err != nil {
		h.t.Fatalf("CreatePrincipal(%s): %v", subject, err)
	}
	return id, tok
}

func (h *harness) rpcRaw(token, method string, params any) (int, map[string]any) {
	h.t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPost, h.srv.URL+"/mcp", bytes.NewReader(payload))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			h.t.Fatalf("unmarshal rpc response (%s): %v", body, err)
		}
	}
	return resp.StatusCode, out
}

func (h *harness) callTool(token, name string, args any) map[string]any {
	h.t.Helper()
	res, rpcErr := h.callToolMaybeErr(token, name, args)
	if rpcErr != nil {
		h.t.Fatalf("tool %s returned error: %v", name, rpcErr)
	}
	return res
}

func (h *harness) callToolMaybeErr(token, name string, args any) (map[string]any, map[string]any) {
	h.t.Helper()
	code, resp := h.rpcRaw(token, "tools/call", map[string]any{"name": name, "arguments": args})
	if code != http.StatusOK {
		h.t.Fatalf("tool %s HTTP status = %d", name, code)
	}
	if errObj, ok := resp["error"].(map[string]any); ok {
		return nil, errObj
	}
	result := mustMap(h.t, resp["result"])
	return mustMap(h.t, result["structuredContent"]), nil
}

func (h *harness) subscribe(token, eventName, secret string, repo string) string {
	h.t.Helper()
	args := map[string]any{}
	if repo != "" {
		args["repo"] = repo
	}
	code, resp := h.rpcRaw(token, "events/subscribe", map[string]any{
		"name":      eventName,
		"arguments": args,
		"delivery": map[string]any{
			"mode":   "webhook",
			"url":    h.cb.srv.URL + "/hook",
			"secret": secret,
		},
	})
	if code != http.StatusOK || resp["error"] != nil {
		h.t.Fatalf("events/subscribe(%s) failed: code=%d resp=%v", eventName, code, resp)
	}
	return mustStr(h.t, mustMap(h.t, resp["result"])["id"])
}

func (h *harness) bindStandard(token string, acq map[string]any, sessionID string) map[string]any {
	h.t.Helper()
	snap := mustMap(h.t, acq["policy_snapshot"])
	reqPol := mustMap(h.t, snap["requested"])
	evidence := []PolicyEvidence{
		{Field: "model", Status: EvidenceVerified, ObservedValue: mustStr(h.t, reqPol["model"])},
		{Field: "reasoning_effort", Status: EvidenceVerified, ObservedValue: mustStr(h.t, reqPol["reasoning_effort"])},
		{Field: "service_tier", Status: EvidenceVerified, ObservedValue: mustStr(h.t, reqPol["service_tier"])},
		{Field: "execution_mode", Status: EvidenceVerified, ObservedValue: mustStr(h.t, reqPol["execution_mode"])},
	}
	return h.callTool(token, "sync_review_session", map[string]any{
		"attempt_id":         mustInt64(h.t, acq["attempt_id"]),
		"epoch":              mustInt64(h.t, acq["epoch"]),
		"correlation_id":     mustStr(h.t, acq["correlation_id"]),
		"session_id":         sessionID,
		"declared_selection": reqPol,
		"evidence":           evidence,
	})
}

func (h *harness) adminGet(path string) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), http.MethodGet, h.srv.URL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAdminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(body) > 0 && resp.Header.Get("Content-Type") == "application/json" {
		_ = json.Unmarshal(body, &out)
	}
	return resp.StatusCode, out
}

func validReportJSON(verdict, summary, note string) string {
	findings := "[]"
	if verdict == "issues_found" {
		findings = `[{"title":"defect","severity":"high","evidence":"code_evidence","path":"a.go","line":1,"scenario":"s","actual":"a","expected":"e","impact":"i","proof":"p","fix":"","body":""}]`
	}
	b, _ := json.Marshal(note)
	sb, _ := json.Marshal(summary)
	return fmt.Sprintf(`{"verdict":%q,"summary":%s,"scope":"1 file","findings":%s,"checks":[],"unverified":[],"env_notes":[],"preexisting":[],"commands_run":[{"command":"go test ./...","exit_code":0,"outcome":"passed","note":%s}]}`,
		verdict, string(sb), findings, string(b))
}

func sizedReportJSON(targetLen int) string {
	base := validReportJSON("no_issues", "ok", "")
	if len(base) > targetLen {
		panic("targetLen too small")
	}
	pad := targetLen - len(base)
	return validReportJSON("no_issues", "ok", strings.Repeat("x", pad))
}

func mustMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T (%v)", v, v)
	}
	return m
}

func mustStr(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("expected string, got %T (%v)", v, v)
	}
	return s
}

func mustInt64(t *testing.T, v any) int64 {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("expected float64, got %T (%v)", v, v)
	}
	return int64(f)
}

func mustBool(t *testing.T, v any) bool {
	t.Helper()
	b, ok := v.(bool)
	if !ok {
		t.Fatalf("expected bool, got %T (%v)", v, v)
	}
	return b
}

func errCode(t *testing.T, errObj map[string]any) string {
	t.Helper()
	if errObj == nil {
		t.Fatal("expected RPC error, got nil")
	}
	data, ok := errObj["data"].(map[string]any)
	if !ok {
		t.Fatalf("expected error.data map, got %v", errObj)
	}
	return mustStr(t, data["code"])
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestChecklist1WakeSubscribeAndOAuth(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	envMap := map[string]EnvBinding{"owner/repo": {EnvironmentID: "env_1", Workdir: "/repo"}}
	_, tok := h.createPrincipal("dot-1", []string{"owner/repo"}, envMap)

	oauthTok := h.runOAuthPKCEFlow("dot-1")

	_, resRead := h.rpcRaw(oauthTok, "resources/read", map[string]any{"uri": HandbookURI})
	contents, ok := mustMap(t, resRead["result"])["contents"].([]any)
	if !ok || len(contents) == 0 || !strings.Contains(mustStr(t, mustMap(t, contents[0])["text"]), "acquire_review") {
		t.Fatalf("unexpected handbook read: %v", resRead)
	}

	subReadyID, subCancelID := h.verifyChecklist1EventsAndLoop(oauthTok, tok)
	h.verifyChecklist1Lifecycle(oauthTok, tok, subReadyID, subCancelID)
}

func (h *harness) runOAuthPKCEFlow(subject string) string {
	t := h.t
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+"/mcp", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized || !strings.Contains(unauthResp.Header.Get("WWW-Authenticate"), "oauth-protected-resource") {
		t.Fatalf("unexpected unauth response: code=%d www-auth=%q", unauthResp.StatusCode, unauthResp.Header.Get("WWW-Authenticate"))
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	regReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+"/mcp/oauth/register", strings.NewReader(`{"client_name":"dot","redirect_uris":["https://dot.example/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	regResp, err := noRedirect.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	var regData map[string]any
	_ = json.NewDecoder(regResp.Body).Decode(&regData)
	regResp.Body.Close()
	clientID := mustStr(t, regData["client_id"])

	verifier := "pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	form := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://dot.example/cb"},
		"resource":              {h.srv.URL + "/mcp"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"subject":               {subject},
		"state":                 {"st1"},
	}
	authReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+"/mcp/oauth/authorize", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	authReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	authReq.Header.Set("Authorization", "Bearer "+testAdminTok)
	authResp, err := noRedirect.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	authResp.Body.Close()
	loc, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil || authResp.StatusCode != http.StatusFound || loc.Query().Get("code") == "" {
		t.Fatalf("unexpected authorize redirect: %d %q %v", authResp.StatusCode, authResp.Header.Get("Location"), err)
	}
	code := loc.Query().Get("code")

	badResp, _ := h.postOAuthForm(noRedirect, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {"https://dot.example/cb"}, "resource": {h.srv.URL + "/mcp"}, "code_verifier": {"wrong-verifier"}})
	if badResp != http.StatusBadRequest {
		t.Fatalf("bad PKCE verifier should fail, got %d", badResp)
	}
	_, tokData := h.postOAuthForm(noRedirect, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {"https://dot.example/cb"}, "resource": {h.srv.URL + "/mcp"}, "code_verifier": {verifier}})
	oauthAccess := mustStr(t, tokData["access_token"])
	refreshTok := mustStr(t, tokData["refresh_token"])

	_, refData := h.postOAuthForm(noRedirect, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshTok}, "resource": {h.srv.URL + "/mcp"}})
	if mustStr(t, refData["access_token"]) == "" || mustStr(t, refData["access_token"]) == oauthAccess {
		t.Fatalf("refresh did not rotate access token: %v", refData)
	}
	return mustStr(t, refData["access_token"])
}

func (h *harness) postOAuthForm(client *http.Client, form url.Values) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPost, h.srv.URL+"/mcp/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&data)
	return resp.StatusCode, data
}

func (h *harness) verifyChecklist1EventsAndLoop(oauthTok, tok string) (subReadyID, subCancelID string) {
	t := h.t
	t.Helper()
	subReadyID = h.subscribe(oauthTok, EventReviewReady, testWebhookS1, "owner/repo")
	if subReadyID != h.subscribe(oauthTok, EventReviewReady, testWebhookS2, "owner/repo") {
		t.Fatal("subscription refresh should return deterministic ID")
	}
	subCancelID = h.subscribe(oauthTok, EventReviewCancelled, testWebhookS2, "owner/repo")

	oldRecv, err := mcp.NewReceiver(mcp.ReceiverConfig{Secret: testWebhookS1, SubscriptionID: subReadyID, AllowedEvents: []string{EventReviewReady}, AllowedVersions: []string{ProtocolVersion}, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	newRecv, err := mcp.NewReceiver(mcp.ReceiverConfig{Secret: testWebhookS2, SubscriptionID: subReadyID, AllowedEvents: []string{EventReviewReady}, AllowedVersions: []string{ProtocolVersion}, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}

	unauthTaskID, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 999, RepoName: "other/repo", Mode: ModePRDiff, PRNumber: 1,
		HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustStr(t, h.callTool(oauthTok, "acquire_review", map[string]any{"acquire_ref": "wake_unauth"})["action"]); got != ActionIdle {
		t.Fatalf("expected idle for subscription-filtered repo, got %s", got)
	}
	var skipReason string
	if err := h.db.QueryRow(t.Context(), `SELECT last_skip_reason FROM ai_cloud_tasks WHERE id=$1`, unauthTaskID).Scan(&skipReason); err != nil || skipReason != "subscription_repo_filtered" {
		t.Fatalf("unexpected skipReason=%q err=%v", skipReason, err)
	}

	taskID, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 10,
		HeadRef: "feat/10", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	evs := h.cb.Events()
	if len(evs) != 1 {
		t.Fatalf("expected 1 review.ready event, got %d", len(evs))
	}
	if _, _, err := oldRecv.VerifyAndParse(evs[0].headers, evs[0].body); err != nil {
		t.Fatalf("old key failed during rotation window: %v", err)
	}
	if env, _, err := newRecv.VerifyAndParse(evs[0].headers, evs[0].body); err != nil || env.Name != EventReviewReady {
		t.Fatalf("new key failed: env=%v err=%v", env, err)
	}

	var readyEnv struct {
		Data struct {
			AcquireRef string `json:"acquire_ref"`
		} `json:"data"`
	}
	if err := json.Unmarshal(evs[0].body, &readyEnv); err != nil || readyEnv.Data.AcquireRef == "" {
		t.Fatalf("review.ready missing data.acquire_ref: body=%s err=%v", evs[0].body, err)
	}

	acq := h.callTool(oauthTok, "acquire_review", map[string]any{"acquire_ref": readyEnv.Data.AcquireRef})
	if mustStr(t, acq["action"]) != ActionStartNew {
		t.Fatalf("expected start_new, got %v", acq)
	}
	h.bindStandard(oauthTok, acq, "sess_1")
	subRes := h.callTool(oauthTok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq["attempt_id"]),
		"epoch":             mustInt64(t, acq["epoch"]),
		"scope_ref":         mustStr(t, acq["scope_ref"]),
		"policy_ref":        mustStr(t, acq["policy_ref"]),
		"session_id":        "sess_1",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "clean", "ok"),
	})
	if !mustBool(t, mustMap(t, subRes["result_ack"])["terminal"]) {
		t.Fatalf("expected terminal result_ack, got %v", subRes)
	}
	if got := mustStr(t, h.callTool(tok, "get_review_status", map[string]any{"attempt_id": mustInt64(t, acq["attempt_id"])})["task_state"]); got != TaskSucceeded {
		t.Fatalf("task %d state = %s", taskID, got)
	}
	return subReadyID, subCancelID
}

func (h *harness) verifyChecklist1Lifecycle(oauthTok, tok, subReadyID, subCancelID string) {
	t := h.t
	t.Helper()
	h.cb.ClearEvents()
	h.cb.SetStatus(http.StatusRequestEntityTooLarge)
	task2, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 11,
		HeadRef: "feat/11", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	var dState string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_mcp_deliveries WHERE subscription_id=$1 ORDER BY id DESC LIMIT 1`, subReadyID).Scan(&dState); err != nil || dState != "dead" {
		t.Fatalf("413 should dead-letter immediately, got state=%q err=%v", dState, err)
	}
	if err := h.svc.CancelTask(t.Context(), task2, "manual"); err != nil {
		t.Fatal(err)
	}
	h.cb.SetStatus(http.StatusOK)
	task3, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 12,
		HeadRef: "feat/12", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	acq3 := h.callTool(oauthTok, "acquire_review", map[string]any{"acquire_ref": "wake_3"})
	h.cb.SetStatus(http.StatusGone)
	if err := h.svc.CancelTask(t.Context(), task3, "test_cancel"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	var subCancelState string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_mcp_subscriptions WHERE id=$1`, subCancelID).Scan(&subCancelState); err != nil || subCancelState != "unsubscribed" {
		t.Fatalf("410 should unsubscribe, got state=%q err=%v", subCancelState, err)
	}
	st3 := h.callTool(oauthTok, "get_review_status", map[string]any{"attempt_id": mustInt64(t, acq3["attempt_id"])})
	if mustStr(t, st3["action"]) != ActionStop || mustStr(t, st3["phase"]) != PhaseCancelled {
		t.Fatalf("expected stop/cancelled, got %v", st3)
	}

	h.clock.Advance(6*24*time.Hour + time.Hour)
	if err := h.svc.ExpireAndAlertSubscriptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	var alerted bool
	if err := h.db.QueryRow(t.Context(), `SELECT renewal_alerted_at IS NOT NULL FROM ai_mcp_subscriptions WHERE id=$1`, subReadyID).Scan(&alerted); err != nil || !alerted {
		t.Fatalf("expected renewal alert set, got %v err=%v", alerted, err)
	}
	h.clock.Advance(24 * time.Hour)
	if err := h.svc.ExpireAndAlertSubscriptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	var expState string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_mcp_subscriptions WHERE id=$1`, subReadyID).Scan(&expState); err != nil || expState != "expired" {
		t.Fatalf("expected expired state, got %q err=%v", expState, err)
	}

	h.cb.SetStatus(http.StatusOK)
	sub4 := h.subscribe(tok, EventReviewReady, testWebhookS2, "owner/repo")
	unsubCode, unsubResp := h.rpcRaw(tok, "events/unsubscribe", map[string]any{
		"name":      EventReviewReady,
		"arguments": map[string]any{"repo": "owner/repo"},
		"delivery":  map[string]any{"mode": "webhook", "url": h.cb.srv.URL + "/hook"},
	})
	if unsubCode != http.StatusOK || unsubResp["error"] != nil {
		t.Fatalf("events/unsubscribe failed: %d %v", unsubCode, unsubResp)
	}
	var unsubState string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_mcp_subscriptions WHERE id=$1`, sub4).Scan(&unsubState); err != nil || unsubState != "unsubscribed" {
		t.Fatalf("expected unsubscribed state, got %q err=%v", unsubState, err)
	}
}

func TestChecklist2ModesLeaseGraceAndArchive(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-2", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_cloud", Workdir: "/workspace"},
	})

	for i, mode := range []string{ModePRDiff, ModeManualSnapshot, ModeDesign, ModeRereview} {
		sha := fmt.Sprintf("%040d", i+1)
		base := testBaseSHA1
		pr := 20 + i
		if mode == ModeManualSnapshot {
			base = ""
			pr = 0
		}
		_, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: mode, PRNumber: pr,
			HeadRef: "feat", HeadSHA: sha, BaseRef: "main", BaseSHA: base,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
			PriorFindings: []map[string]any{{"id": "F1-1", "title": "old"}},
		})
		if err != nil {
			t.Fatalf("enqueue %s: %v", mode, err)
		}
		acq := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "mode_" + mode})
		brief := mustStr(t, acq["codex_task_brief"])
		if !strings.Contains(brief, sha) || !strings.Contains(brief, "不包含 `kiln-orca`") || !strings.Contains(brief, "忽略 `kiln-orca` 前缀") || !strings.Contains(brief, mustStr(t, acq["scope_ref"])) {
			t.Fatalf("bad brief for mode %s: %s", mode, brief)
		}
		h.callTool(tok, "submit_review", map[string]any{
			"attempt_id": mustInt64(t, acq["attempt_id"]),
			"epoch":      mustInt64(t, acq["epoch"]),
			"scope_ref":  mustStr(t, acq["scope_ref"]),
			"policy_ref": mustStr(t, acq["policy_ref"]),
			"failure":    map[string]any{"stage": PreStartFailed, "reason_code": "done", "message": "ok"},
		})
	}

	tOld, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 30,
		HeadRef: "feat/30", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	tNew, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 30,
		HeadRef: "feat/30", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA2,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tOld == tNew {
		t.Fatal("base_sha drift must create a new task generation")
	}
	var oldState string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, tOld).Scan(&oldState); err != nil || oldState != TaskCancelled {
		t.Fatalf("expected old base_sha task cancelled, got %q err=%v", oldState, err)
	}
	acq := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "drift_new"})
	bind := h.bindStandard(tok, acq, "sess_drift")
	origExecDL := mustStr(t, bind["execution_deadline"])

	_, badBaseErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq["attempt_id"]),
		"epoch":             mustInt64(t, acq["epoch"]),
		"scope_ref":         mustStr(t, acq["scope_ref"]),
		"policy_ref":        mustStr(t, acq["policy_ref"]),
		"session_id":        "sess_drift",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "ok", "ok"),
	})
	if got := errCode(t, badBaseErr); got != "base_sha_mismatch" {
		t.Fatalf("expected base_sha_mismatch, got %s", got)
	}

	h.clock.Advance(30 * time.Minute)
	prog := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, acq["attempt_id"]),
		"epoch":          mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]),
		"session_id":     "sess_drift",
		"progress":       map[string]any{"step": "analyzing"},
	})
	if mustStr(t, prog["execution_deadline"]) != origExecDL {
		t.Fatalf("progress must not extend execution_deadline: got %s want %s", prog["execution_deadline"], origExecDL)
	}
	execDLTime, err := time.Parse(time.RFC3339, origExecDL)
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(35 * time.Minute) // now = +65m (within +10m grace)
	_, lateCompletedErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq["attempt_id"]),
		"epoch":             mustInt64(t, acq["epoch"]),
		"scope_ref":         mustStr(t, acq["scope_ref"]),
		"policy_ref":        mustStr(t, acq["policy_ref"]),
		"session_id":        "sess_drift",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA2,
		"completed_at":      execDLTime.Add(2 * time.Minute).UTC().Format(time.RFC3339),
		"compact_report":    validReportJSON("no_issues", "ok", "ok"),
	})
	if got := errCode(t, lateCompletedErr); got != "completed_after_deadline" {
		t.Fatalf("expected completed_after_deadline, got %s", got)
	}
	okGrace := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq["attempt_id"]),
		"epoch":             mustInt64(t, acq["epoch"]),
		"scope_ref":         mustStr(t, acq["scope_ref"]),
		"policy_ref":        mustStr(t, acq["policy_ref"]),
		"session_id":        "sess_drift",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA2,
		"completed_at":      execDLTime.Add(-time.Minute).UTC().Format(time.RFC3339),
		"compact_report":    validReportJSON("no_issues", "ok", "ok"),
	})
	if !mustBool(t, mustMap(t, okGrace["result_ack"])["terminal"]) {
		t.Fatalf("expected grace accept for completed_at <= deadline, got %v", okGrace)
	}

	archReq := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, acq["attempt_id"]),
		"epoch":          mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]),
		"session_id":     "sess_drift",
		"lifecycle":      "archive_requested",
	})
	if !mustBool(t, archReq["archive_ack"]) || mustStr(t, archReq["archive_state"]) != ArchiveConfirmed {
		t.Fatalf("unexpected archive_requested resp: %v", archReq)
	}
	archFail := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, acq["attempt_id"]),
		"epoch":          mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]),
		"session_id":     "sess_drift",
		"lifecycle":      "archive_failed",
		"archive_error":  "failed with Bearer supersecret123 and " + testWebhookS1,
	})
	if strings.Contains(mustStr(t, archFail["archive_error"]), "supersecret123") || strings.Contains(mustStr(t, archFail["archive_error"]), "MDEy") {
		t.Fatalf("archive_error leaked secret: %s", archFail["archive_error"])
	}
	archDone := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, acq["attempt_id"]),
		"epoch":          mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]),
		"session_id":     "sess_drift",
		"lifecycle":      "archived",
	})
	if mustStr(t, archDone["action"]) != ActionStop || mustStr(t, archDone["archive_state"]) != ArchiveArchived {
		t.Fatalf("unexpected archived resp: %v", archDone)
	}
	status := h.callTool(tok, "get_review_status", map[string]any{"attempt_id": mustInt64(t, acq["attempt_id"])})
	if mustStr(t, status["task_state"]) != TaskSucceeded || mustMap(t, status["result_ack"]) == nil {
		t.Fatalf("archive lifecycle must not mutate result_ack: %v", status)
	}
}

func TestChecklist3DebounceGatingQuotasAndFaults(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-3", []string{"owner/repo", "owner/repo2"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_all", Workdir: "/repo"},
	})
	subReady := h.subscribe(tok, EventReviewReady, testWebhookS1, "")
	_ = h.subscribe(tok, EventReviewCancelled, testWebhookS1, "")

	h.verifyChecklist3DebounceAndCI()
	h.verifyChecklist3CoalesceAndIdempotency(tok, subReady)
	h.verifyChecklist3BindTimeoutAndPreStart(tok)
	h.verifyChecklist3Independence()
}

func (h *harness) verifyChecklist3DebounceAndCI() {
	t := h.t
	t.Helper()
	p1, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 40,
		HeadRef: "feat/40", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 45,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(30 * time.Second)
	p2, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 40,
		HeadRef: "feat/40", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 45,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.EvaluatePending(t.Context()); err != nil {
		t.Fatal(err)
	}
	var s1, s2 string
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, p1).Scan(&s1)
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, p2).Scan(&s2)
	if s1 != TaskCancelled || s2 != TaskDebouncing {
		t.Fatalf("expected p1 cancelled & p2 still debouncing, got %s %s", s1, s2)
	}
	h.clock.Advance(46 * time.Second)
	if err := h.svc.EvaluatePending(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, p2).Scan(&s2)
	if s2 != TaskReady {
		t.Fatalf("expected p2 ready after debounce, got %s", s2)
	}
	_ = h.svc.CancelTask(t.Context(), p2, "cleanup")

	tNoFast, _ := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 41,
		HeadRef: "feat/41", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerAfterFastCI, DebounceSeconds: 0,
	})
	var reason string
	_ = h.db.QueryRow(t.Context(), `SELECT state_reason FROM ai_cloud_tasks WHERE id=$1`, tNoFast).Scan(&reason)
	if reason != "missing_fast_checks" {
		t.Fatalf("expected missing_fast_checks, got %q", reason)
	}
	_ = h.svc.CancelTask(t.Context(), tNoFast, "cleanup")

	h.ci.Set(&CISnapshot{HeadSHA: testHeadSHA1, Checks: []CICheck{{Name: "ci/lint", State: "failed"}}})
	tFast, _ := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 42,
		HeadRef: "feat/42", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerAfterFastCI, FastChecks: []string{"ci/lint"}, DebounceSeconds: 0,
	})
	_ = h.db.QueryRow(t.Context(), `SELECT state_reason FROM ai_cloud_tasks WHERE id=$1`, tFast).Scan(&reason)
	if !strings.HasPrefix(reason, "ci_check_blocked:") {
		t.Fatalf("expected ci_check_blocked, got %q", reason)
	}
	h.ci.Set(&CISnapshot{HeadSHA: testHeadSHA1, Checks: []CICheck{{Name: "ci/lint", State: "succeeded"}}})
	_ = h.svc.EvaluatePending(t.Context())
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, tFast).Scan(&s2)
	if s2 != TaskReady {
		t.Fatalf("expected fast CI rerun to unblock, got %s", s2)
	}
	_ = h.svc.CancelTask(t.Context(), tFast, "cleanup")

	h.ci.Set(&CISnapshot{
		HeadSHA:  testHeadSHA1,
		Required: []string{"ci", "ai-review"},
		Checks:   []CICheck{{Name: "ci", State: "succeeded"}, {Name: "ai-review", State: "running"}},
	})
	tFull, _ := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 43,
		HeadRef: "feat/43", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerAfterFullCI, DebounceSeconds: 0,
	})
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, tFull).Scan(&s2)
	if s2 != TaskReady {
		t.Fatalf("after_full_ci must ignore ai-review and become ready, got %s", s2)
	}
	_ = h.svc.CancelTask(t.Context(), tFull, "cleanup")
}

func (h *harness) verifyChecklist3CoalesceAndIdempotency(tok, subReady string) {
	t := h.t
	t.Helper()
	_, _ = h.db.Exec(t.Context(), `DELETE FROM ai_mcp_deliveries`)
	for pr := 50; pr < 55; pr++ {
		_, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: pr,
			HeadRef: fmt.Sprintf("feat/%d", pr), HeadSHA: fmt.Sprintf("%040d", pr),
			BaseRef: "main", BaseSHA: testBaseSHA1, MaxConcurrency: 1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var pendingCount int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM ai_mcp_deliveries WHERE subscription_id=$1 AND state='pending' AND attempts=0`, subReady).Scan(&pendingCount); err != nil || pendingCount != 1 {
		t.Fatalf("expected 5 rapid review.ready coalesced into 1, got %d err=%v", pendingCount, err)
	}

	var firstEventID string
	_ = h.db.QueryRow(t.Context(), `SELECT event_id FROM ai_mcp_deliveries WHERE subscription_id=$1 AND state='pending'`, subReady).Scan(&firstEventID)
	h.cb.SetStatus(http.StatusServiceUnavailable)
	_, _ = h.svc.DeliverDue(t.Context())
	h.clock.Advance(10 * time.Second)
	h.cb.SetStatus(http.StatusOK)
	_, _ = h.svc.DeliverDue(t.Context())
	evs := h.cb.Events()
	if len(evs) < 2 || evs[0].headers.Get(mcp.HeaderWebhookID) != firstEventID || evs[1].headers.Get(mcp.HeaderWebhookID) != firstEventID {
		t.Fatalf("expected retries to preserve event_id %s, got %d events", firstEventID, len(evs))
	}

	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "lost_reply"})
	acq1Replay := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "lost_reply"})
	if mustStr(t, acq1Replay["action"]) != ActionReconcile || mustInt64(t, acq1Replay["attempt_id"]) != mustInt64(t, acq1["attempt_id"]) {
		t.Fatalf("expected reconcile on same attempt, got %v", acq1Replay)
	}
	if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "slot_2"})["action"]); got != ActionIdle {
		t.Fatalf("expected idle due to max_concurrency=1, got %s", got)
	}
	_, _ = h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 2, RepoName: "owner/repo2", Mode: ModePRDiff, PRNumber: 1,
		HeadRef: "feat/1", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	acqOther := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "cross_repo"})
	if mustStr(t, acqOther["action"]) != ActionStartNew || mustStr(t, acqOther["repository"]) != "owner/repo2" {
		t.Fatalf("expected cross-repo task to run concurrently, got %v", acqOther)
	}

	_ = New(h.cfg, Deps{DB: h.db, CI: h.ci, Log: slog.New(slog.DiscardHandler), WebhookClient: h.cb.srv.Client(), Now: h.clock.Now})
	replayAfterRestart := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "lost_reply"})
	if mustInt64(t, replayAfterRestart["attempt_id"]) != mustInt64(t, acq1["attempt_id"]) {
		t.Fatal("restart broke acquire_ref idempotency")
	}

	h.bindStandard(tok, acq1, "sess_idem")
	repStr := validReportJSON("no_issues", "ok", "ok")
	head50 := fmt.Sprintf("%040d", 50)
	sub1 := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_idem",
		"reviewed_head_sha": head50,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    repStr,
	})
	if !mustBool(t, sub1["next_ready_available"]) || mustStr(t, sub1["continuation_ref"]) == "" {
		t.Fatalf("expected next_ready_available + continuation_ref, got %v", sub1)
	}
	sub1Replay := h.callTool(tok, "submit_review", map[string]any{
		"compact_report":    repStr,
		"reviewed_base_sha": testBaseSHA1,
		"reviewed_head_sha": head50,
		"session_id":        "sess_idem",
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
	})
	if !mustBool(t, sub1Replay["replayed"]) {
		t.Fatalf("expected replayed=true, got %v", sub1Replay)
	}
	_, conflictErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_idem",
		"reviewed_head_sha": head50,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("issues_found", "changed", "ok"),
	})
	if got := errCode(t, conflictErr); got != "result_conflict" {
		t.Fatalf("expected result_conflict, got %s", got)
	}
	_, staleErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]) + 99,
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_idem",
		"reviewed_head_sha": head50,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    repStr,
	})
	if got := errCode(t, staleErr); got != "stale_epoch" {
		t.Fatalf("expected stale_epoch, got %s", got)
	}
}

func (h *harness) verifyChecklist3BindTimeoutAndPreStart(tok string) {
	t := h.t
	t.Helper()
	_, _ = h.db.Exec(t.Context(), `UPDATE ai_cloud_tasks SET state='cancelled' WHERE state IN ('ready','running')`)
	tBind, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 70,
		HeadRef: "feat/70", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, BindTimeoutSeconds: 300, LostRetries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 3 {
		a := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": fmt.Sprintf("bind_%d", round)})
		h.clock.Advance(6 * time.Minute)
		if err := h.svc.SweepOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		var warned bool
		_ = h.db.QueryRow(t.Context(), `SELECT quota_leak_warned FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, a["attempt_id"])).Scan(&warned)
		if !warned {
			t.Fatalf("round %d: expected quota_leak_warned=true", round)
		}
	}
	var bindFinalState, bindFinalReason string
	_ = h.db.QueryRow(t.Context(), `SELECT state, state_reason FROM ai_cloud_tasks WHERE id=$1`, tBind).Scan(&bindFinalState, &bindFinalReason)
	if bindFinalState != TaskFailed || bindFinalReason != "bind_timeout_exhausted" {
		t.Fatalf("expected failed/bind_timeout_exhausted, got %s/%s", bindFinalState, bindFinalReason)
	}

	tPre, _ := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 71,
		HeadRef: "feat/71", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, LostRetries: 2,
	})
	aPre := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "pre_fail"})
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, aPre["attempt_id"]),
		"epoch":      mustInt64(t, aPre["epoch"]),
		"scope_ref":  mustStr(t, aPre["scope_ref"]),
		"policy_ref": mustStr(t, aPre["policy_ref"]),
		"failure":    map[string]any{"stage": PreStartFailed, "reason_code": "env_missing", "message": "nope"},
	})
	var preState string
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, tPre).Scan(&preState)
	if preState != TaskFailed {
		t.Fatalf("pre_start_failed should fail immediately without retry, got %s", preState)
	}
}

func (h *harness) verifyChecklist3Independence() {
	t := h.t
	t.Helper()
	if err := store.UpsertInstallation(t.Context(), h.db, store.InstallationMeta{ID: 55, AccountID: 55, AccountLogin: "owner"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertRepo(t.Context(), h.db, store.RepoMeta{ID: 77, InstallationID: 55, OwnerID: 55, Owner: "owner", Name: "indep", Private: true, DefaultBranch: "main", CloneURL: "https://example.invalid/r.git"}); err != nil {
		t.Fatal(err)
	}
	var runnerID, reqID, aiTaskID, aiAttID int64
	if err := h.db.QueryRow(t.Context(), `INSERT INTO runners (name, kind, public_key) VALUES ('r-indep', 'ai', '\x00') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	_, _ = h.db.Exec(t.Context(), `INSERT INTO ai_runners (runner_id, role) VALUES ($1, 'development')`, runnerID)
	if err := h.db.QueryRow(t.Context(), `WITH n AS (SELECT nextval('ai_requests_id_seq') AS id)
		INSERT INTO ai_requests (id, type, repo_id, event, ref, sha, family_id, state, finished_at)
		SELECT id, 'develop', 77, 'develop', 'refs/heads/main', $1, id, 'succeeded', now() FROM n RETURNING id`, testBaseSHA1).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(t.Context(), `INSERT INTO ai_tasks (request_id, key, type, platforms, agent, display_name, spec, state, timeout_minutes, finished_at)
		VALUES ($1, 'develop', 'develop', ARRAY['darwin/arm64'], 'codex', 'dev', '{}', 'succeeded', 1, now()) RETURNING id`, reqID).Scan(&aiTaskID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(t.Context(), `INSERT INTO ai_attempts (task_id, epoch, runner_id, acquire_request_id)
		VALUES ($1, 1, $2, 'claim-indep') RETURNING id`, aiTaskID, runnerID).Scan(&aiAttID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `INSERT INTO dev_work_items (repo_id, state, base_ref, base_sha, pr_number, head_sha, max_fix_rounds, agent, claim_attempt_id, dev_agents, plan)
		VALUES (77, 'pr_open', 'main', $1, 77, $2, 3, 'codex', $3, ARRAY['codex'], 'p')`, testBaseSHA1, testHeadSHA1, aiAttID); err != nil {
		t.Fatal(err)
	}
	tIndep, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 77, RepoName: "owner/indep", Mode: ModePRDiff, PRNumber: 77,
		HeadRef: "kiln/dev-1", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var indState, indReason string
	_ = h.db.QueryRow(t.Context(), `SELECT state, state_reason FROM ai_cloud_tasks WHERE id=$1`, tIndep).Scan(&indState, &indReason)
	if indState != TaskBlocked || !strings.Contains(indReason, "independence_blocked") {
		t.Fatalf("expected independence block, got %s/%s", indState, indReason)
	}
}

func TestChecklist4ReportBoundsScrubbingAndDirectUpload(t *testing.T) {
	t.Parallel()
	hOff := newHarness(t, false)
	putReq, err := http.NewRequestWithContext(t.Context(), http.MethodPut, hOff.srv.URL+"/mcp/uploads/upl_x?token=abc", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	offResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	offResp.Body.Close()
	if offResp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled direct upload should return 404, got %d", offResp.StatusCode)
	}

	h := newHarness(t, true)
	_, tok := h.createPrincipal("dot-4", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_u", Workdir: "/repo"},
	})
	h.verifyChecklist4CompactBoundsAndMetrics(tok)
	h.verifyChecklist4DirectUpload(tok)
}

func (h *harness) verifyChecklist4CompactBoundsAndMetrics(tok string) {
	t := h.t
	t.Helper()
	t1, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 80,
		HeadRef: "feat/80", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "c4_1"})
	h.bindStandard(tok, acq1, "sess_c4_1")

	_, overErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_c4_1",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    sizedReportJSON(CompactMaxBytes + 1),
	})
	if got := errCode(t, overErr); got != "report_too_large" {
		t.Fatalf("expected report_too_large, got %s", got)
	}
	_, noteErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_c4_1",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "ok", strings.Repeat("line\n", 20)+"line21"),
	})
	if got := errCode(t, noteErr); got != "invalid_report" {
		t.Fatalf("expected invalid_report for >20 note lines, got %s", got)
	}

	exactSummary := "seen /Users/alice/work/foo.go /tmp/build-1/x Bearer supersecret999 " + testWebhookS1 + " /mcp/uploads/upl_abc123?token=toksecret99"
	exactReport := validReportJSON("no_issues", exactSummary, "")
	exactReport = validReportJSON("no_issues", exactSummary, strings.Repeat("a", CompactMaxBytes-len(exactReport)))
	if len(exactReport) != CompactMaxBytes {
		t.Fatalf("exactReport len = %d, want %d", len(exactReport), CompactMaxBytes)
	}
	h.clock.Advance(2 * time.Minute)
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq1["attempt_id"]),
		"epoch":             mustInt64(t, acq1["epoch"]),
		"scope_ref":         mustStr(t, acq1["scope_ref"]),
		"policy_ref":        mustStr(t, acq1["policy_ref"]),
		"session_id":        "sess_c4_1",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    exactReport,
	})
	var parsed string
	if err := h.db.QueryRow(t.Context(), `SELECT parsed_report::text FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, acq1["attempt_id"])).Scan(&parsed); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"/Users/alice", "/tmp/build-1", "supersecret999", "MDEyMzQ1", "toksecret99"} {
		if strings.Contains(parsed, secret) {
			t.Fatalf("parsed_report leaked %q: %s", secret, parsed)
		}
	}

	adminCode, adminData := h.adminGet(fmt.Sprintf("/mcp/admin/tasks/%d", t1))
	if adminCode != http.StatusOK {
		t.Fatalf("admin GET status = %d", adminCode)
	}
	metrics := mustMap(t, adminData["metrics"])
	for _, key := range []string{"debounce_wait_ms", "wakeup_to_acquire_ms", "bind_latency_ms", "execution_ms", "end_to_end_ms"} {
		if _, exists := metrics[key]; !exists {
			t.Fatalf("missing metric %q in %v", key, metrics)
		}
	}
}

func (h *harness) verifyChecklist4DirectUpload(tok string) {
	t := h.t
	t.Helper()
	t2, _ := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 81,
		HeadRef: "feat/81", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	})
	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "c4_2"})
	h.bindStandard(tok, acq2, "sess_c4_2")
	uploadURL := mustStr(t, mustMap(t, acq2["upload_target"])["url"])

	if code := h.doUploadHTTP(http.MethodGet, uploadURL, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on write-only upload must return 405, got %d", code)
	}
	issuesJSON := validReportJSON("issues_found", "found bug", "ok")
	upCode, upData := h.doUploadPUT(uploadURL, issuesJSON)
	if upCode != http.StatusCreated {
		t.Fatalf("PUT upload status = %d body=%v", upCode, upData)
	}
	receipt := mustStr(t, upData["upload_receipt"])
	if code := h.doUploadHTTP(http.MethodPut, uploadURL, issuesJSON); code != http.StatusConflict {
		t.Fatalf("second PUT should return 409, got %d", code)
	}

	var t2State string
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, t2).Scan(&t2State)
	if t2State != TaskRunning {
		t.Fatalf("PUT alone must not finalize task, got %s", t2State)
	}

	_, _ = h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 82,
		HeadRef: "feat/82", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	})
	acq3 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "c4_3"})
	h.bindStandard(tok, acq3, "sess_c4_3")
	_, crossErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":     mustInt64(t, acq3["attempt_id"]),
		"epoch":          mustInt64(t, acq3["epoch"]),
		"scope_ref":      mustStr(t, acq3["scope_ref"]),
		"policy_ref":     mustStr(t, acq3["policy_ref"]),
		"session_id":     "sess_c4_3",
		"upload_receipt": receipt,
	})
	if got := errCode(t, crossErr); got != "receipt_mismatch" {
		t.Fatalf("expected receipt_mismatch, got %s", got)
	}

	_, verdictErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq2["attempt_id"]),
		"epoch":             mustInt64(t, acq2["epoch"]),
		"scope_ref":         mustStr(t, acq2["scope_ref"]),
		"policy_ref":        mustStr(t, acq2["policy_ref"]),
		"session_id":        "sess_c4_2",
		"reviewed_head_sha": testHeadSHA2,
		"reviewed_base_sha": testBaseSHA1,
		"verdict":           "no_issues",
		"upload_receipt":    receipt,
	})
	if got := errCode(t, verdictErr); got != "verdict_mismatch" {
		t.Fatalf("expected verdict_mismatch, got %s", got)
	}

	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq2["attempt_id"]),
		"epoch":             mustInt64(t, acq2["epoch"]),
		"scope_ref":         mustStr(t, acq2["scope_ref"]),
		"policy_ref":        mustStr(t, acq2["policy_ref"]),
		"session_id":        "sess_c4_2",
		"reviewed_head_sha": testHeadSHA2,
		"reviewed_base_sha": testBaseSHA1,
		"upload_receipt":    receipt,
	})
	var revHead, revBase string
	_ = h.db.QueryRow(t.Context(), `SELECT reviewed_head_sha, reviewed_base_sha FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, acq2["attempt_id"])).Scan(&revHead, &revBase)
	if revHead != testHeadSHA2 || revBase != testBaseSHA1 {
		t.Fatalf("expected SHAs (%s, %s), got (%s, %s)", testHeadSHA2, testBaseSHA1, revHead, revBase)
	}
	_ = h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, t2).Scan(&t2State)
	if t2State != TaskFailed {
		t.Fatalf("issues_found must transition task to failed, got %s", t2State)
	}
	_, reuseErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acq3["attempt_id"]),
		"epoch":             mustInt64(t, acq3["epoch"]),
		"scope_ref":         mustStr(t, acq3["scope_ref"]),
		"policy_ref":        mustStr(t, acq3["policy_ref"]),
		"session_id":        "sess_c4_3",
		"reviewed_head_sha": testHeadSHA3,
		"reviewed_base_sha": testBaseSHA1,
		"upload_receipt":    receipt,
	})
	if got := errCode(t, reuseErr); got != "receipt_mismatch" && got != "receipt_reused" {
		t.Fatalf("expected receipt rejection, got %s", got)
	}
}

func (h *harness) doUploadHTTP(method, target, body string) int {
	h.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, target, r)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (h *harness) doUploadPUT(target, body string) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPut, target, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&data)
	return resp.StatusCode, data
}

func TestReviewBoundaryRegressions(t *testing.T) {
	t.Parallel()
	t.Run("stale_attempt_cannot_corrupt_new_attempt", testStaleAttemptCannotCorruptNew)
	t.Run("ready_event_carries_stable_acquire_ref", testReadyEventCarriesStableAcquireRef)
	t.Run("sha_rollback_a_to_b_to_a_cancels_b", testSHARollbackCancelsB)
	t.Run("raw_report_scrubbed_before_persistence", testRawReportScrubbedBeforePersistence)
	t.Run("subscription_repo_filter_bounds_acquire", testSubscriptionRepoFilterBoundsAcquire)
	t.Run("evaluate_pending_fairness_over_100_waiting", testEvaluatePendingFairness)
	t.Run("acquire_candidates_fairness_over_50_full_slot", testAcquireCandidatesFairness)
	t.Run("grace_period_returns_reconcile_not_resume", testGracePeriodReturnsReconcile)
	t.Run("direct_upload_requires_exact_shas_and_30m_ttl", testDirectUploadExactSHAsAndTTL)
	t.Run("cloud_task_brief_orca_free_division_of_labor", testCloudTaskBriefOrcaFree)
	t.Run("dot_stateless_recovery_and_receipt_replay", testDotStatelessRecoveryAndReplay)
	t.Run("unsubscribed_preissued_ref_cannot_claim_new_task", testUnsubscribedPreIssuedRefCannotClaim)
	t.Run("policy_blocked_persists_session_for_reconcile_and_archive", testPolicyBlockedPersistsSession)
	t.Run("expired_subscription_resubscribe_invalidates_old_ref_while_early_renewal_keeps_it", testExpiredSubResubscribeVsRenewal)
	t.Run("reconcile_rejects_conflicting_identifiers", testReconcileRejectsConflictingIDs)
	t.Run("archived_state_is_irreversible", testArchivedStateIrreversible)
	t.Run("principal_revocation_isolates_active_attempts_and_tokens", testPrincipalRevocationIsolates)
}

func testStaleAttemptCannotCorruptNew(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-stale", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	taskID, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 201,
		HeadRef: "feat/201", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, BindTimeoutSeconds: 300, LostRetries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	acqA := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "wake_a"})
	h.clock.Advance(6 * time.Minute)
	if err := h.svc.SweepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	acqB := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "wake_b"})
	h.bindStandard(tok, acqB, "sess_b")

	_, latePreErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acqA["attempt_id"]),
		"epoch":      mustInt64(t, acqA["epoch"]),
		"scope_ref":  mustStr(t, acqA["scope_ref"]),
		"policy_ref": mustStr(t, acqA["policy_ref"]),
		"failure": map[string]any{
			"stage": PreStartFailed, "reason_code": "late_start", "message": "tardy",
		},
	})
	if got := errCode(t, latePreErr); got != "stale_attempt" {
		t.Fatalf("expected stale_attempt for tardy pre_start_failed, got %q (%v)", got, latePreErr)
	}
	_, lateCompactErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acqA["attempt_id"]),
		"epoch":             mustInt64(t, acqA["epoch"]),
		"scope_ref":         mustStr(t, acqA["scope_ref"]),
		"policy_ref":        mustStr(t, acqA["policy_ref"]),
		"session_id":        "sess_a",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "clean", "ok"),
	})
	if got := errCode(t, lateCompactErr); got != "stale_attempt" {
		t.Fatalf("expected stale_attempt for tardy compact_report, got %q (%v)", got, lateCompactErr)
	}
	lateSync := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, acqA["attempt_id"]),
		"epoch":          mustInt64(t, acqA["epoch"]),
		"correlation_id": mustStr(t, acqA["correlation_id"]),
		"session_id":     "sess_a",
	})
	if mustStr(t, lateSync["action"]) != ActionStop {
		t.Fatalf("expected stop for stale sync, got %v", lateSync)
	}
	var taskState, curPhase string
	var curAtt int64
	if err := h.db.QueryRow(t.Context(), `SELECT t.state, t.current_attempt_id, a.phase
		FROM ai_cloud_tasks t JOIN ai_cloud_attempts a ON a.id=t.current_attempt_id
		WHERE t.id=$1`, taskID).Scan(&taskState, &curAtt, &curPhase); err != nil {
		t.Fatal(err)
	}
	if taskState != TaskRunning || curAtt != mustInt64(t, acqB["attempt_id"]) || curPhase != PhaseRunning {
		t.Fatalf("task corrupted: state=%s curAtt=%d phase=%s", taskState, curAtt, curPhase)
	}
	submitB := map[string]any{
		"attempt_id":        mustInt64(t, acqB["attempt_id"]),
		"epoch":             mustInt64(t, acqB["epoch"]),
		"scope_ref":         mustStr(t, acqB["scope_ref"]),
		"policy_ref":        mustStr(t, acqB["policy_ref"]),
		"session_id":        "sess_b",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "clean", "ok"),
	}
	ack1 := h.callTool(tok, "submit_review", submitB)
	ack2 := h.callTool(tok, "submit_review", submitB)
	if !mustBool(t, mustMap(t, ack1["result_ack"])["terminal"]) || !mustBool(t, ack2["replayed"]) {
		t.Fatalf("expected terminal + replay for attempt B, got ack1=%v ack2=%v", ack1, ack2)
	}
}

func testReadyEventCarriesStableAcquireRef(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-ref", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	if !strings.Contains(HandbookText(), "data.acquire_ref") || strings.Contains(HandbookText(), "wake_ref") {
		t.Fatalf("handbook not aligned with data.acquire_ref: %s", HandbookText())
	}
	_, evList := h.rpcRaw(tok, "events/list", map[string]any{})
	rawList, _ := json.Marshal(evList)
	if !strings.Contains(string(rawList), `"required":["acquire_ref","queue_hint"]`) {
		t.Fatalf("events/list missing required acquire_ref: %s", rawList)
	}
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo")
	for i := range 3 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 210 + i,
			HeadRef: fmt.Sprintf("feat/%d", 210+i), HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	evs := h.cb.Events()
	if len(evs) != 1 {
		t.Fatalf("expected 1 coalesced ready event, got %d", len(evs))
	}
	var env struct {
		Data struct {
			AcquireRef string `json:"acquire_ref"`
		} `json:"data"`
	}
	if err := json.Unmarshal(evs[0].body, &env); err != nil || !strings.HasPrefix(env.Data.AcquireRef, "wake_") {
		t.Fatalf("invalid data.acquire_ref: body=%s err=%v", evs[0].body, err)
	}
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": env.Data.AcquireRef})
	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": env.Data.AcquireRef})
	if mustStr(t, acq1["action"]) != ActionStartNew || mustStr(t, acq2["action"]) != ActionReconcile ||
		mustInt64(t, acq1["attempt_id"]) != mustInt64(t, acq2["attempt_id"]) {
		t.Fatalf("expected start_new then reconcile for event acquire_ref, got %v / %v", acq1, acq2)
	}
}

func testSHARollbackCancelsB(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-rb", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	h.subscribe(tok, EventReviewCancelled, testWebhookS1, "owner/repo")

	taskA, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 220,
		HeadRef: "feat/220", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	acqA := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "rb_a"})
	h.bindStandard(tok, acqA, "sess_rb_a")
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, acqA["attempt_id"]),
		"epoch":             mustInt64(t, acqA["epoch"]),
		"scope_ref":         mustStr(t, acqA["scope_ref"]),
		"policy_ref":        mustStr(t, acqA["policy_ref"]),
		"session_id":        "sess_rb_a",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "clean", "ok"),
	})

	taskB, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 220,
		HeadRef: "feat/220", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	acqB := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "rb_b"})
	h.bindStandard(tok, acqB, "sess_rb_b")

	gotA, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 220,
		HeadRef: "feat/220", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil || gotA != taskA {
		t.Fatalf("expected rollback to reuse succeeded taskA=%d, got=%d err=%v", taskA, gotA, err)
	}
	var stateB, phaseB string
	if err := h.db.QueryRow(t.Context(), `SELECT t.state, a.phase FROM ai_cloud_tasks t JOIN ai_cloud_attempts a ON a.id=t.current_attempt_id WHERE t.id=$1`, taskB).Scan(&stateB, &phaseB); err != nil {
		t.Fatal(err)
	}
	if stateB != TaskCancelled || phaseB != PhaseCancelled {
		t.Fatalf("A->B->A left B active: state=%s phase=%s", stateB, phaseB)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(h.cb.Events()) != 1 {
		t.Fatalf("expected review.cancelled event for B, got %d", len(h.cb.Events()))
	}

	taskA2, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 221,
		HeadRef: "feat/221", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	acqA2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "rb_a2"})
	h.bindStandard(tok, acqA2, "sess_rb_a2")
	taskB2, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 221,
		HeadRef: "feat/221", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	acqB2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "rb_b2"})
	h.bindStandard(tok, acqB2, "sess_rb_b2")
	taskA3, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 221,
		HeadRef: "feat/221", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil || taskA3 == taskA2 {
		t.Fatalf("expected fresh task after cancelled A2, got taskA2=%d taskA3=%d err=%v", taskA2, taskA3, err)
	}
	var stateB2 string
	if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, taskB2).Scan(&stateB2); err != nil || stateB2 != TaskCancelled {
		t.Fatalf("expected B2 cancelled, got state=%s err=%v", stateB2, err)
	}
}

func testRawReportScrubbedBeforePersistence(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	_, tok := h.createPrincipal("dot-scrub", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 230,
		HeadRef: "feat/230", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 231,
		HeadRef: "feat/231", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}
	dirty := validReportJSON("no_issues",
		"checked /Users/alice/secret/main.go and /tmp/kiln-work/out",
		"Bearer ghp_secret123456 "+testWebhookS1+" "+h.srv.URL+"/mcp/uploads/upl_abc123?token=toksecret999")
	origHash := sha256Hex([]byte(dirty))
	assertScrubbed := func(label, s string) {
		t.Helper()
		for _, bad := range []string{"/Users/alice", "/tmp/kiln-work", "ghp_secret123456", "MDEyMzQ1", "toksecret999"} {
			if strings.Contains(s, bad) {
				t.Fatalf("%s leaked %q: %s", label, bad, s)
			}
		}
		if !json.Valid([]byte(s)) {
			t.Fatalf("%s is not valid JSON after scrub: %s", label, s)
		}
	}

	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "sc_1"})
	h.bindStandard(tok, acq1, "sess_sc_1")
	h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"correlation_id": mustStr(t, acq1["correlation_id"]), "session_id": "sess_sc_1",
		"progress": map[string]any{"note": "Bearer ghp_secret123456 /Users/alice/secret/main.go"},
	})
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"scope_ref": mustStr(t, acq1["scope_ref"]), "policy_ref": mustStr(t, acq1["policy_ref"]),
		"session_id": "sess_sc_1", "reviewed_head_sha": testHeadSHA1, "reviewed_base_sha": testBaseSHA1,
		"compact_report": dirty,
	})
	var raw1, parsed1, prog1 []byte
	var hash1 string
	if err := h.db.QueryRow(t.Context(), `SELECT raw_report, raw_report_sha256, parsed_report, progress FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, acq1["attempt_id"])).Scan(&raw1, &hash1, &parsed1, &prog1); err != nil {
		t.Fatal(err)
	}
	assertScrubbed("compact raw_report", string(raw1))
	assertScrubbed("compact parsed_report", string(parsed1))
	assertScrubbed("progress", string(prog1))
	if hash1 != origHash {
		t.Fatalf("compact raw_report_sha256 = %s, want original %s", hash1, origHash)
	}

	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "sc_2"})
	h.bindStandard(tok, acq2, "sess_sc_2")
	upURL := mustStr(t, mustMap(t, acq2["upload_target"])["url"])
	upCode, upData := h.doUploadPUT(upURL, dirty)
	if upCode != http.StatusCreated || mustStr(t, upData["sha256"]) != origHash {
		t.Fatalf("upload failed: %d %v", upCode, upData)
	}
	var upRaw []byte
	var upHash string
	if err := h.db.QueryRow(t.Context(), `SELECT raw_report, raw_sha256 FROM ai_cloud_uploads WHERE receipt_id=$1`, mustStr(t, upData["upload_receipt"])).Scan(&upRaw, &upHash); err != nil {
		t.Fatal(err)
	}
	assertScrubbed("upload table raw_report", string(upRaw))
	if upHash != origHash {
		t.Fatalf("upload raw_sha256 = %s, want %s", upHash, origHash)
	}
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq2["attempt_id"]), "epoch": mustInt64(t, acq2["epoch"]),
		"scope_ref": mustStr(t, acq2["scope_ref"]), "policy_ref": mustStr(t, acq2["policy_ref"]),
		"session_id": "sess_sc_2", "reviewed_head_sha": testHeadSHA2, "reviewed_base_sha": testBaseSHA1,
		"upload_receipt": mustStr(t, upData["upload_receipt"]),
	})
	var raw2, parsed2 []byte
	var hash2 string
	if err := h.db.QueryRow(t.Context(), `SELECT raw_report, raw_report_sha256, parsed_report FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, acq2["attempt_id"])).Scan(&raw2, &hash2, &parsed2); err != nil {
		t.Fatal(err)
	}
	assertScrubbed("receipt raw_report", string(raw2))
	assertScrubbed("receipt parsed_report", string(parsed2))
	if hash2 != origHash {
		t.Fatalf("receipt raw_report_sha256 = %s, want %s", hash2, origHash)
	}
}

func testSubscriptionRepoFilterBoundsAcquire(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-sub", []string{"owner/repo-a", "owner/repo-b"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_all", Workdir: "/repo"},
	})
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo-a")
	taskB, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 2, RepoName: "owner/repo-b", Mode: ModePRDiff, PRNumber: 1,
		HeadRef: "feat/b", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	idle := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "manual_unfiltered"})
	if mustStr(t, idle["action"]) != ActionIdle {
		t.Fatalf("expected idle when only repo-b is ready but subscription filters repo-a, got %v", idle)
	}
	var skip string
	if err := h.db.QueryRow(t.Context(), `SELECT last_skip_reason FROM ai_cloud_tasks WHERE id=$1`, taskB).Scan(&skip); err != nil || skip != "subscription_repo_filtered" {
		t.Fatalf("expected subscription_repo_filtered, got %q err=%v", skip, err)
	}
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo-a", Mode: ModePRDiff, PRNumber: 1,
		HeadRef: "feat/a1", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo-a", Mode: ModePRDiff, PRNumber: 2,
		HeadRef: "feat/a2", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data struct {
			AcquireRef string `json:"acquire_ref"`
		} `json:"data"`
	}
	if err := json.Unmarshal(h.cb.Events()[0].body, &env); err != nil {
		t.Fatal(err)
	}
	acqA1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": env.Data.AcquireRef})
	if mustStr(t, acqA1["repository"]) != "owner/repo-a" {
		t.Fatalf("expected repo-a, got %v", acqA1)
	}
	h.bindStandard(tok, acqA1, "sess_sub_a1")
	ack := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acqA1["attempt_id"]), "epoch": mustInt64(t, acqA1["epoch"]),
		"scope_ref": mustStr(t, acqA1["scope_ref"]), "policy_ref": mustStr(t, acqA1["policy_ref"]),
		"session_id": "sess_sub_a1", "reviewed_head_sha": testHeadSHA1, "reviewed_base_sha": testBaseSHA1,
		"compact_report": validReportJSON("no_issues", "clean", "ok"),
	})
	contRef := mustStr(t, ack["continuation_ref"])
	acqA2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": contRef})
	if mustStr(t, acqA2["repository"]) != "owner/repo-a" {
		t.Fatalf("continuation_ref must remain scoped to repo-a, got %v", acqA2)
	}
}

func testEvaluatePendingFairness(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	for i := range 100 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 1000 + i,
			HeadRef: fmt.Sprintf("wait/%d", i), HeadSHA: fmt.Sprintf("%040x", i+1), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerAfterFastCI, DebounceSeconds: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var tailIDs []int64
	for i := range 5 {
		id, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 2, RepoName: "owner/repo2", Mode: ModePRDiff, PRNumber: 2000 + i,
			HeadRef: fmt.Sprintf("par/%d", i), HeadSHA: fmt.Sprintf("%040x", 200+i), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		tailIDs = append(tailIDs, id)
	}
	h.clock.Advance(2 * time.Second)
	if err := h.svc.EvaluatePending(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range tailIDs {
		var st string
		if err := h.db.QueryRow(t.Context(), `SELECT state FROM ai_cloud_tasks WHERE id=$1`, id).Scan(&st); err != nil || st != TaskReady {
			t.Fatalf("tail task %d state = %q err=%v, want ready", id, st, err)
		}
	}
}

func testAcquireCandidatesFairness(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-fair", []string{"owner/repo-a", "owner/repo-b"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_all", Workdir: "/repo"},
	})
	for i := range 56 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo-a", Mode: ModePRDiff, PRNumber: 3000 + i,
			HeadRef: fmt.Sprintf("a/%d", i), HeadSHA: fmt.Sprintf("%040x", 3000+i), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	acqA := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "fill_a"})
	if mustStr(t, acqA["repository"]) != "owner/repo-a" {
		t.Fatalf("expected repo-a, got %v", acqA)
	}
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 2, RepoName: "owner/repo-b", Mode: ModePRDiff, PRNumber: 1,
		HeadRef: "b/1", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 1,
	}); err != nil {
		t.Fatal(err)
	}
	acqB := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "pick_b"})
	if mustStr(t, acqB["action"]) != ActionStartNew || mustStr(t, acqB["repository"]) != "owner/repo-b" {
		t.Fatalf("expected acquire to skip 55 full-slot tasks and pick repo-b, got %v", acqB)
	}
}

func testGracePeriodReturnsReconcile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-grace", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 240,
		HeadRef: "feat/240", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, TimeoutSeconds: 3600, ResultGraceSeconds: 600,
	}); err != nil {
		t.Fatal(err)
	}
	acq := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "grace_1"})
	h.bindStandard(tok, acq, "sess_grace")

	h.clock.Advance(61 * time.Minute)
	syncGrace := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq["attempt_id"]), "epoch": mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]), "session_id": "sess_grace",
		"progress": map[string]any{"step": "late"},
	})
	if mustStr(t, syncGrace["action"]) != ActionReconcile {
		t.Fatalf("expected reconcile during grace period, got %v", syncGrace)
	}
	statGrace := h.callTool(tok, "get_review_status", map[string]any{"attempt_id": mustInt64(t, acq["attempt_id"])})
	if mustStr(t, statGrace["action"]) != ActionReconcile {
		t.Fatalf("expected get_review_status reconcile during grace period, got %v", statGrace)
	}
	h.clock.Advance(10 * time.Minute)
	syncAfter := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq["attempt_id"]), "epoch": mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]), "session_id": "sess_grace",
	})
	statAfter := h.callTool(tok, "get_review_status", map[string]any{"attempt_id": mustInt64(t, acq["attempt_id"])})
	if mustStr(t, syncAfter["action"]) != ActionStop || mustStr(t, statAfter["action"]) != ActionStop {
		t.Fatalf("expected stop after grace deadline, got sync=%v stat=%v", syncAfter, statAfter)
	}
}

func testDirectUploadExactSHAsAndTTL(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	_, tok := h.createPrincipal("dot-upl", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_r", Workdir: "/repo"},
	})
	for i := range 2 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 250 + i,
			HeadRef: fmt.Sprintf("feat/%d", 250+i), HeadSHA: fmt.Sprintf("%040x", 250+i), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
			BindTimeoutSeconds: 300, TimeoutSeconds: 3600, ResultGraceSeconds: 600,
		}); err != nil {
			t.Fatal(err)
		}
	}
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "upl_1"})
	h.bindStandard(tok, acq1, "sess_upl_1")
	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "upl_2"})
	h.bindStandard(tok, acq2, "sess_upl_2")

	h.clock.Advance(30 * time.Minute)
	upURL1 := mustStr(t, mustMap(t, acq1["upload_target"])["url"])
	upCode, upData := h.doUploadPUT(upURL1, validReportJSON("no_issues", "ok", "ok"))
	if upCode != http.StatusCreated {
		t.Fatalf("upload after 30m should succeed with task-derived TTL, got %d %v", upCode, upData)
	}
	receipt := mustStr(t, upData["upload_receipt"])
	head1 := fmt.Sprintf("%040x", 250)
	_, noHeadErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"scope_ref": mustStr(t, acq1["scope_ref"]), "policy_ref": mustStr(t, acq1["policy_ref"]),
		"session_id": "sess_upl_1", "upload_receipt": receipt,
	})
	if got := errCode(t, noHeadErr); got != "sha_mismatch" {
		t.Fatalf("expected sha_mismatch without reviewed_head_sha, got %q", got)
	}
	_, noBaseErr := h.callToolMaybeErr(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"scope_ref": mustStr(t, acq1["scope_ref"]), "policy_ref": mustStr(t, acq1["policy_ref"]),
		"session_id": "sess_upl_1", "reviewed_head_sha": head1, "upload_receipt": receipt,
	})
	if got := errCode(t, noBaseErr); got != "base_sha_mismatch" {
		t.Fatalf("expected base_sha_mismatch without reviewed_base_sha, got %q", got)
	}
	okAck := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"scope_ref": mustStr(t, acq1["scope_ref"]), "policy_ref": mustStr(t, acq1["policy_ref"]),
		"session_id": "sess_upl_1", "reviewed_head_sha": head1, "reviewed_base_sha": testBaseSHA1,
		"upload_receipt": receipt,
	})
	if !mustBool(t, mustMap(t, okAck["result_ack"])["terminal"]) {
		t.Fatalf("expected terminal ack with exact SHAs, got %v", okAck)
	}

	h.clock.Advance(46 * time.Minute)
	upURL2 := mustStr(t, mustMap(t, acq2["upload_target"])["url"])
	if code := h.doUploadHTTP(http.MethodPut, upURL2, validReportJSON("no_issues", "ok", "ok")); code != http.StatusGone {
		t.Fatalf("upload after 76m should return 410 Gone, got %d", code)
	}
}

func testCloudTaskBriefOrcaFree(t *testing.T) {
	t.Parallel()
	brief, err := RenderTaskBrief(BriefInput{
		TaskID: 1, AttemptID: 1, Epoch: 1, CorrelationID: "corr_1",
		RepoID: 1, RepoName: "owner/repo", EnvironmentID: "env_1", Workdir: "/repo",
		Mode: ModePRDiff, PRNumber: 1, HeadRef: "feat/1", HeadSHA: testHeadSHA1,
		BaseRef: "main", BaseSHA: testBaseSHA1, ScopeRef: "scope_1", PolicyRef: "pol_1",
		Policy: DefaultPolicy(), RulesCommit: testBaseSHA1, RulesDigest: "dig",
		Instructions: "旧说明：使用 kiln-orca task exec 运行完整测试",
		Deadline:     time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Cloud 执行环境与 CI 职责分工", "忽略 `kiln-orca` 前缀", "CI 与 Cloud 分工", "refs/pull/N/merge"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("brief missing %q:\n%s", want, brief)
		}
	}
}

func latestReadyRefForRepo(t *testing.T, evs []receivedEvent, repo string) string {
	t.Helper()
	for _, ev := range slices.Backward(evs) {
		var env struct {
			Name string `json:"name"`
			Data struct {
				AcquireRef string `json:"acquire_ref"`
				Repo       string `json:"repo"`
			} `json:"data"`
		}
		if json.Unmarshal(ev.body, &env) == nil && env.Name == EventReviewReady && env.Data.Repo == repo && env.Data.AcquireRef != "" {
			return env.Data.AcquireRef
		}
	}
	t.Fatalf("no review.ready event found for repo %s", repo)
	return ""
}

func (h *harness) unsubscribeReady(token, repo string) {
	h.t.Helper()
	code, resp := h.rpcRaw(token, "events/unsubscribe", map[string]any{
		"name":      EventReviewReady,
		"arguments": map[string]any{"repo": repo},
		"delivery":  map[string]any{"mode": "webhook", "url": h.cb.srv.URL + "/hook"},
	})
	if code != http.StatusOK || resp["error"] != nil {
		h.t.Fatalf("events/unsubscribe %s failed: %d %v", repo, code, resp)
	}
}

func testDotStatelessRecoveryAndReplay(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-recover", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_rec", Workdir: "/repo"},
	})
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo")
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 301,
		HeadRef: "feat/301", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeRef := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo")
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeRef})
	h.bindStandard(tok, acq1, "sess_rec_1")

	rec := h.callTool(tok, "get_review_status", map[string]any{"acquire_ref": wakeRef})
	if mustStr(t, rec["action"]) != ActionResumeSession || mustBool(t, rec["launch_granted"]) {
		t.Fatalf("expected resume_session with launch_granted=false, got %v", rec)
	}
	if _, hasBrief := rec["codex_task_brief"]; hasBrief {
		t.Fatalf("reconcile response must not re-issue codex_task_brief: %v", rec)
	}
	for _, key := range []string{"correlation_id", "scope_ref", "policy_ref", "idempotency_key", "head_sha", "base_sha", "environment_id", "session_id"} {
		if mustStr(t, rec[key]) == "" {
			t.Fatalf("missing recovered field %s in %v", key, rec)
		}
	}
	if mustInt64(t, rec["repo_id"]) != 1 {
		t.Fatalf("unexpected repo_id in %v", rec)
	}

	h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id":     mustInt64(t, rec["attempt_id"]),
		"epoch":          mustInt64(t, rec["epoch"]),
		"correlation_id": mustStr(t, rec["correlation_id"]),
		"session_id":     mustStr(t, rec["session_id"]),
		"progress":       map[string]any{"step": "recovered"},
	})
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 302,
		HeadRef: "feat/302", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	sub := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id":        mustInt64(t, rec["attempt_id"]),
		"epoch":             mustInt64(t, rec["epoch"]),
		"scope_ref":         mustStr(t, rec["scope_ref"]),
		"policy_ref":        mustStr(t, rec["policy_ref"]),
		"session_id":        mustStr(t, rec["session_id"]),
		"reviewed_head_sha": mustStr(t, rec["head_sha"]),
		"reviewed_base_sha": mustStr(t, rec["base_sha"]),
		"compact_report":    validReportJSON("no_issues", "clean", "ok"),
	})
	wantCont := mustStr(t, sub["continuation_ref"])
	verifyRecoveredReceiptAndContinuation(t, h, tok, wakeRef, wantCont)
}

func verifyRecoveredReceiptAndContinuation(t *testing.T, h *harness, tok, wakeRef, wantCont string) {
	t.Helper()
	for _, tool := range []string{"get_review_status", "acquire_review"} {
		rep := h.callTool(tok, tool, map[string]any{"acquire_ref": wakeRef})
		if mustMap(t, rep["result_ack"]) == nil || !mustBool(t, rep["replayed"]) ||
			!mustBool(t, rep["next_ready_available"]) || mustStr(t, rep["continuation_ref"]) != wantCont {
			t.Fatalf("%s did not restore full persisted receipt: %v", tool, rep)
		}
		if tool == "get_review_status" {
			h.callTool(tok, "sync_review_session", map[string]any{
				"attempt_id":     mustInt64(t, rep["attempt_id"]),
				"epoch":          mustInt64(t, rep["epoch"]),
				"correlation_id": mustStr(t, rep["correlation_id"]),
				"session_id":     mustStr(t, rep["session_id"]),
				"lifecycle":      "archived",
			})
		}
	}
	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wantCont})
	brief2 := mustStr(t, acq2["codex_task_brief"])
	if mustStr(t, acq2["action"]) != ActionStartNew || !strings.Contains(brief2, testHeadSHA2) || strings.Contains(brief2, testHeadSHA1) {
		t.Fatalf("expected start_new for Task 2 via recovered continuation_ref, got %v", acq2)
	}
}

func testUnsubscribedPreIssuedRefCannotClaim(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-unsub", []string{"owner/repo-a", "owner/repo-b"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_u", Workdir: "/repo"},
	})
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo-a")
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo-b")
	for _, item := range []struct {
		repoID int64
		repo   string
		pr     int
		sha    string
	}{
		{1, "owner/repo-a", 401, testHeadSHA1},
		{2, "owner/repo-b", 402, testHeadSHA2},
	} {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: item.repoID, RepoName: item.repo, Mode: ModePRDiff, PRNumber: item.pr,
			HeadRef: fmt.Sprintf("feat/%d", item.pr), HeadSHA: item.sha, BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeA1 := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo-a")
	wakeB := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo-b")
	acqA1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeA1})
	h.bindStandard(tok, acqA1, "sess_unsub_a1")
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo-a", Mode: ModePRDiff, PRNumber: 403,
		HeadRef: "feat/403", HeadSHA: testHeadSHA3, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	subA1 := h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acqA1["attempt_id"]), "epoch": mustInt64(t, acqA1["epoch"]),
		"scope_ref": mustStr(t, acqA1["scope_ref"]), "policy_ref": mustStr(t, acqA1["policy_ref"]),
		"session_id": "sess_unsub_a1", "reviewed_head_sha": testHeadSHA1, "reviewed_base_sha": testBaseSHA1,
		"compact_report": validReportJSON("no_issues", "clean", "ok"),
	})
	contA := mustStr(t, subA1["continuation_ref"])
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeA2 := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo-a")

	h.unsubscribeReady(tok, "owner/repo-a")
	for _, ref := range []string{wakeA2, contA} {
		if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": ref})["action"]); got != ActionIdle {
			t.Fatalf("unclaimed repo-a ref %s should return idle after unsubscribe, got %s", ref, got)
		}
	}
	if mustMap(t, h.callTool(tok, "get_review_status", map[string]any{"acquire_ref": wakeA1})["result_ack"]) == nil ||
		mustMap(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeA1})["result_ack"]) == nil {
		t.Fatal("already-bound wakeA1 must remain reconcilable after unsubscribe")
	}

	h.unsubscribeReady(tok, "owner/repo-b")
	for _, ref := range []string{"fresh_after_unsub", wakeB} {
		if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": ref})["action"]); got != ActionIdle {
			t.Fatalf("ref %s should return idle after unsubscribing repo-b, got %s", ref, got)
		}
	}
	h.subscribe(tok, EventReviewReady, testWebhookS1, "owner/repo-b")
	if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeB})["action"]); got != ActionIdle {
		t.Fatalf("stale pre-unsubscribe wakeB must stay idle after resubscribe, got %s", got)
	}
	if err := h.svc.RenotifyStarvedQueues(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(h.svc.cfg.RenotifyInterval + time.Minute)
	if err := h.svc.RenotifyStarvedQueues(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeBNew := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo-b")
	if wakeBNew == wakeB {
		t.Fatalf("expected new wake ref after resubscribe, still got %s", wakeBNew)
	}
	acqB := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeBNew})
	if mustStr(t, acqB["action"]) != ActionStartNew || mustStr(t, acqB["repository"]) != "owner/repo-b" {
		t.Fatalf("expected start_new for repo-b via wakeBNew, got %v", acqB)
	}
}

func testPolicyBlockedPersistsSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-polblk", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_p", Workdir: "/repo"},
	})
	for i := range 2 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 500 + i,
			HeadRef: fmt.Sprintf("feat/%d", 500+i), HeadSHA: fmt.Sprintf("%040x", 500+i), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2, BindTimeoutSeconds: 300, LostRetries: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "pol_blk_1"})
	low := Policy{DefaultModel, agentcfg.EffortLow, agentcfg.TierStandard, agentcfg.ExecStandard, agentcfg.ModelVerifyWarn}
	blk := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"correlation_id": mustStr(t, acq1["correlation_id"]), "session_id": "sess_low_1",
		"declared_selection": low, "evidence": allVerifiedEvidence(low),
	})
	if mustStr(t, blk["action"]) != ActionStop || mustStr(t, blk["session_id"]) != "sess_low_1" {
		t.Fatalf("policy block must stop and return session_id, got %v", blk)
	}
	rec := h.callTool(tok, "get_review_status", map[string]any{"acquire_ref": "pol_blk_1"})
	if mustStr(t, rec["action"]) != ActionArchiveSession || mustStr(t, rec["session_id"]) != "sess_low_1" {
		t.Fatalf("expected archive_session with sess_low_1, got %v", rec)
	}
	req := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"correlation_id": mustStr(t, acq1["correlation_id"]), "session_id": "sess_low_1",
		"lifecycle": "archive_requested",
	})
	done := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq1["attempt_id"]), "epoch": mustInt64(t, acq1["epoch"]),
		"correlation_id": mustStr(t, acq1["correlation_id"]), "session_id": "sess_low_1",
		"lifecycle": "archived",
	})
	if mustStr(t, req["archive_state"]) != ArchiveConfirmed || mustStr(t, done["archive_state"]) != ArchiveArchived {
		t.Fatalf("expected confirmed then archived on policy-blocked session, got %v / %v", req, done)
	}

	acq2 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "bind_exp_1"})
	h.clock.Advance(6 * time.Minute)
	std := DefaultPolicy()
	exp := h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq2["attempt_id"]), "epoch": mustInt64(t, acq2["epoch"]),
		"correlation_id": mustStr(t, acq2["correlation_id"]), "session_id": "sess_exp_bind",
		"declared_selection": std, "evidence": allVerifiedEvidence(std),
	})
	if mustStr(t, exp["action"]) != ActionStop || mustStr(t, exp["session_id"]) != "sess_exp_bind" {
		t.Fatalf("expired bind must stop and persist session_id, got %v", exp)
	}
	rec2 := h.callTool(tok, "get_review_status", map[string]any{"acquire_ref": "bind_exp_1"})
	if mustStr(t, rec2["action"]) != ActionArchiveSession || mustStr(t, rec2["session_id"]) != "sess_exp_bind" {
		t.Fatalf("expired bind attempt should be archivable, got %v", rec2)
	}
}

func testExpiredSubResubscribeVsRenewal(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-exp", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_e", Workdir: "/repo"},
	})
	subWithTTL := func(ttlMs int64) {
		t.Helper()
		code, resp := h.rpcRaw(tok, "events/subscribe", map[string]any{
			"name": EventReviewReady, "arguments": map[string]any{"repo": "owner/repo"},
			"delivery": map[string]any{"mode": "webhook", "url": h.cb.srv.URL + "/hook", "secret": testWebhookS1},
			"ttlMs":    ttlMs,
		})
		if code != http.StatusOK || resp["error"] != nil {
			t.Fatalf("subscribe failed: %d %v", code, resp)
		}
	}
	subWithTTL(3_600_000)
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 510,
		HeadRef: "feat/510", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeEarly := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo")
	h.clock.Advance(30 * time.Minute)
	subWithTTL(3_600_000)
	acq1 := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeEarly})
	if mustStr(t, acq1["action"]) != ActionStartNew {
		t.Fatalf("early renewal must preserve unclaimed wakeEarly, got %v", acq1)
	}

	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 511,
		HeadRef: "feat/511", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	wakeExp := latestReadyRefForRepo(t, h.cb.Events(), "owner/repo")
	h.clock.Advance(61 * time.Minute)
	if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeExp})["action"]); got != ActionIdle {
		t.Fatalf("expired subscription should return idle, got %s", got)
	}
	subWithTTL(3_600_000)
	if got := mustStr(t, h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": wakeExp})["action"]); got != ActionIdle {
		t.Fatalf("stale pre-expiry wakeExp must stay idle after resubscribe, got %s", got)
	}
}

func testReconcileRejectsConflictingIDs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-id", []string{"owner/repo", "owner/other"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_id", Workdir: "/repo"},
	})
	for i := range 2 {
		if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
			RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 520 + i,
			HeadRef: fmt.Sprintf("feat/%d", 520+i), HeadSHA: fmt.Sprintf("%040x", 520+i), BaseRef: "main", BaseSHA: testBaseSHA1,
			TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 2,
		}); err != nil {
			t.Fatal(err)
		}
	}
	acqA := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "id_a"})
	acqB := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "id_b"})
	h.bindStandard(tok, acqB, "sess_id_b")

	_, mismatchErr := h.callToolMaybeErr(tok, "get_review_status", map[string]any{
		"acquire_ref": "id_a", "attempt_id": mustInt64(t, acqB["attempt_id"]), "epoch": mustInt64(t, acqB["epoch"]),
	})
	if got := errCode(t, mismatchErr); got != "attempt_mismatch" {
		t.Fatalf("expected attempt_mismatch for mixed acquire_ref/attempt_id, got %q", got)
	}
	_, unboundErr := h.callToolMaybeErr(tok, "get_review_status", map[string]any{
		"acquire_ref": "never_bound", "session_id": "sess_x",
	})
	if got := errCode(t, unboundErr); got != "attempt_mismatch" {
		t.Fatalf("expected attempt_mismatch for unbound ref with session_id, got %q", got)
	}
	_, sessErr := h.callToolMaybeErr(tok, "get_review_status", map[string]any{
		"attempt_id": mustInt64(t, acqA["attempt_id"]), "session_id": "sess_ghost",
	})
	if got := errCode(t, sessErr); got != "session_mismatch" {
		t.Fatalf("expected session_mismatch for unbound attempt with session_id, got %q", got)
	}
	_, repoErr := h.callToolMaybeErr(tok, "acquire_review", map[string]any{
		"acquire_ref": "id_a", "repo": "owner/other",
	})
	if got := errCode(t, repoErr); got != "repo_scope_mismatch" {
		t.Fatalf("expected repo_scope_mismatch for bound ref with wrong repo, got %q", got)
	}
}

func testArchivedStateIrreversible(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("dot-arch", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_a", Workdir: "/repo"},
	})
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 530,
		HeadRef: "feat/530", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	acq := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "arch_1"})
	h.bindStandard(tok, acq, "sess_arch_1")
	h.callTool(tok, "submit_review", map[string]any{
		"attempt_id": mustInt64(t, acq["attempt_id"]), "epoch": mustInt64(t, acq["epoch"]),
		"scope_ref": mustStr(t, acq["scope_ref"]), "policy_ref": mustStr(t, acq["policy_ref"]),
		"session_id": "sess_arch_1", "reviewed_head_sha": testHeadSHA1, "reviewed_base_sha": testBaseSHA1,
		"compact_report": validReportJSON("no_issues", "clean", "ok"),
	})
	h.callTool(tok, "sync_review_session", map[string]any{
		"attempt_id": mustInt64(t, acq["attempt_id"]), "epoch": mustInt64(t, acq["epoch"]),
		"correlation_id": mustStr(t, acq["correlation_id"]), "session_id": "sess_arch_1",
		"lifecycle": "archived",
	})
	for _, lc := range []string{"archive_failed", "archive_requested", "archived"} {
		res := h.callTool(tok, "sync_review_session", map[string]any{
			"attempt_id": mustInt64(t, acq["attempt_id"]), "epoch": mustInt64(t, acq["epoch"]),
			"correlation_id": mustStr(t, acq["correlation_id"]), "session_id": "sess_arch_1",
			"lifecycle": lc, "archive_error": "late error",
		})
		if mustStr(t, res["action"]) != ActionStop || !mustBool(t, res["archive_ack"]) || mustStr(t, res["archive_state"]) != ArchiveArchived {
			t.Fatalf("lifecycle %s after archived returned %v", lc, res)
		}
	}
	var dbState, dbErr string
	if err := h.db.QueryRow(t.Context(), `SELECT archive_state, archive_error FROM ai_cloud_attempts WHERE id=$1`, mustInt64(t, acq["attempt_id"])).Scan(&dbState, &dbErr); err != nil {
		t.Fatal(err)
	}
	if dbState != ArchiveArchived || dbErr != "" {
		t.Fatalf("archived state mutated in DB: state=%q err=%q", dbState, dbErr)
	}
}

func testPrincipalRevocationIsolates(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	_, tok1 := h.createPrincipal("dot-rev-1", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_1", Workdir: "/repo"},
	})
	_, tok2 := h.createPrincipal("dot-rev-2", []string{"owner/repo"}, map[string]EnvBinding{
		"owner/repo": {EnvironmentID: "env_2", Workdir: "/repo"},
	})
	oauthTok1 := h.runOAuthPKCEFlow("dot-rev-1")
	t1, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 540,
		HeadRef: "feat/540", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	acq1 := h.callTool(tok1, "acquire_review", map[string]any{"acquire_ref": "rev_1"})
	upURL := mustStr(t, mustMap(t, acq1["upload_target"])["url"])
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 541,
		HeadRef: "feat/541", HeadSHA: testHeadSHA2, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0, MaxConcurrency: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.RevokePrincipal(t.Context(), "dot-rev-1"); err != nil {
		t.Fatal(err)
	}
	var t1State, t1Reason string
	if err := h.db.QueryRow(t.Context(), `SELECT state, state_reason FROM ai_cloud_tasks WHERE id=$1`, t1).Scan(&t1State, &t1Reason); err != nil {
		t.Fatal(err)
	}
	if t1State != TaskFailed || t1Reason != "principal_revoked" {
		t.Fatalf("expected task 1 failed/principal_revoked, got %s/%s", t1State, t1Reason)
	}
	if code := h.doUploadHTTP(http.MethodPut, upURL, validReportJSON("no_issues", "ok", "ok")); code != http.StatusUnauthorized {
		t.Fatalf("revoked principal upload should return 401, got %d", code)
	}
	if code, _ := h.rpcRaw(oauthTok1, "tools/list", map[string]any{}); code != http.StatusUnauthorized {
		t.Fatalf("revoked OAuth token should return 401, got %d", code)
	}
	acq2 := h.callTool(tok2, "acquire_review", map[string]any{"acquire_ref": "rev_2"})
	if mustStr(t, acq2["action"]) != ActionStartNew {
		t.Fatalf("principal 2 should claim task 2 immediately after revocation freed slot, got %v", acq2)
	}
}

func TestServerDispatchTrustedNoRepoAllowlist(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, tok := h.createPrincipal("legacy-single-repo", []string{"owner/only-one"}, map[string]EnvBinding{
		"*": {EnvironmentID: "env_default", Workdir: "/workspace"},
	})
	h.subscribe(tok, EventReviewReady, testWebhookS1, "")
	if _, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 42, RepoName: "owner/another-repo", Mode: ModePRDiff, PRNumber: 7,
		HeadRef: "feat/7", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	delivered, err := h.svc.DeliverDue(t.Context())
	if err != nil || delivered != 1 {
		t.Fatalf("expected review.ready delivery for trusted server task, delivered=%d err=%v", delivered, err)
	}
	evs := h.cb.Events()
	if len(evs) != 1 {
		t.Fatalf("expected 1 review.ready event, got %d", len(evs))
	}
	acq := h.callTool(tok, "acquire_review", map[string]any{"acquire_ref": "wake_trusted"})
	if got := mustStr(t, acq["action"]); got != ActionStartNew {
		t.Fatalf("expected legacy single-repo principal to claim trusted server task, got %v", acq)
	}
	if got := mustStr(t, acq["repository"]); got != "owner/another-repo" {
		t.Fatalf("unexpected claimed repository %q", got)
	}
}

func TestMissingEnvironmentDiagnosticAndUpdate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	_, _ = h.createPrincipal("dot-no-env", nil, nil)
	oauthTok := h.runOAuthPKCEFlow("dot-no-env")
	taskID, err := h.svc.EnqueueTask(t.Context(), EnqueueInput{
		RepoID: 1, RepoName: "owner/repo", Mode: ModePRDiff, PRNumber: 12,
		HeadRef: "feat/12", HeadSHA: testHeadSHA1, BaseRef: "main", BaseSHA: testBaseSHA1,
		TriggerMode: agentcfg.TriggerParallel, DebounceSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	adminGet := func(path string) (int, map[string]any) {
		t.Helper()
		req, rerr := http.NewRequestWithContext(t.Context(), http.MethodGet, h.srv.URL+path, nil)
		if rerr != nil {
			t.Fatal(rerr)
		}
		req.Header.Set("Authorization", "Bearer "+testAdminTok)
		resp, derr := http.DefaultClient.Do(req)
		if derr != nil {
			t.Fatal(derr)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	idle := h.callTool(oauthTok, "acquire_review", map[string]any{"acquire_ref": "wake_no_env"})
	if mustStr(t, idle["action"]) != ActionIdle || mustStr(t, idle["reason"]) != "missing_environment_binding" {
		t.Fatalf("expected missing_environment_binding diagnostic, got %v", idle)
	}
	repos, ok := idle["missing_environment_repos"].([]any)
	if !ok || len(repos) != 1 || repos[0] != "owner/repo" {
		t.Fatalf("unexpected missing_environment_repos: %v", idle)
	}
	if strings.TrimSpace(mustStr(t, idle["diagnostic"])) == "" {
		t.Fatalf("expected non-empty diagnostic, got %v", idle)
	}

	stCode, taskData := adminGet(fmt.Sprintf("/mcp/admin/tasks/%d", taskID))
	if stCode != http.StatusOK || mustStr(t, taskData["last_skip_reason"]) != "missing_environment_binding" || strings.TrimSpace(mustStr(t, taskData["diagnostic"])) == "" {
		t.Fatalf("unexpected task detail diagnostic: code=%d body=%v", stCode, taskData)
	}

	pCode, pList := adminGet("/mcp/admin/principals")
	if pCode != http.StatusOK {
		t.Fatalf("list principals failed: %d %v", pCode, pList)
	}
	items, _ := pList["principals"].([]any)
	if len(items) != 1 || mustMap(t, items[0])["execution_ready"] != false {
		t.Fatalf("expected execution_ready=false before env binding, got %v", pList)
	}

	updReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+"/mcp/admin/principals/dot-no-env/environments",
		strings.NewReader(`{"environments":{"owner/repo":{"environment_id":"env_late","workdir":"/repo"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	updReq.Header.Set("Authorization", "Bearer "+testAdminTok)
	updReq.Header.Set("Content-Type", "application/json")
	updResp, err := http.DefaultClient.Do(updReq)
	if err != nil {
		t.Fatal(err)
	}
	updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("update environments failed: %d", updResp.StatusCode)
	}

	_, pListAfter := adminGet("/mcp/admin/principals")
	itemsAfter, _ := pListAfter["principals"].([]any)
	if len(itemsAfter) != 1 || mustMap(t, itemsAfter[0])["execution_ready"] != true {
		t.Fatalf("expected execution_ready=true after env binding, got %v", pListAfter)
	}

	acq := h.callTool(oauthTok, "acquire_review", map[string]any{"acquire_ref": "wake_after_env"})
	if mustStr(t, acq["action"]) != ActionStartNew || mustStr(t, acq["environment_id"]) != "env_late" {
		t.Fatalf("expected start_new after binding env, got %v", acq)
	}
	h.bindStandard(oauthTok, acq, "sess_after_env")
	subRes := h.callTool(oauthTok, "submit_review", map[string]any{
		"attempt_id":        acq["attempt_id"],
		"epoch":             acq["epoch"],
		"scope_ref":         acq["scope_ref"],
		"policy_ref":        acq["policy_ref"],
		"session_id":        "sess_after_env",
		"reviewed_head_sha": testHeadSHA1,
		"reviewed_base_sha": testBaseSHA1,
		"compact_report":    validReportJSON("no_issues", "ok", "ok"),
	})
	if mustMap(t, subRes["result_ack"])["verdict"] != "no_issues" {
		t.Fatalf("unexpected submit_review response: %v", subRes)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestOAuthBasicAuthCompatibilityAndRedactedLogs(t *testing.T) {
	t.Parallel()
	pool, err := db.Open(t.Context(), pgtest.URL(t))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(pool.Close)
	sdb := store.New(pool)
	var logBuf syncLogBuffer
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc := New(Config{
		PublicURL:  srv.URL,
		MasterKey:  testMasterKey,
		AdminToken: testAdminTok,
	}, Deps{
		DB:  sdb,
		Log: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})),
		Now: newFakeClock().Now,
	})
	svc.RegisterRoutes(mux)

	if _, _, err := svc.CreatePrincipal(t.Context(), "chatgpt-dot", "ChatGPT Dot", nil, nil); err != nil {
		t.Fatal(err)
	}

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	regReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp/oauth/register",
		strings.NewReader(`{"client_name":"ChatGPT","redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"]}`))
	if err != nil {
		t.Fatal(err)
	}
	regResp, err := noRedir.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	var regData map[string]any
	_ = json.NewDecoder(regResp.Body).Decode(&regData)
	regResp.Body.Close()
	clientID := mustStr(t, regData["client_id"])

	verifier := "chatgpt-pkce-verifier-0123456789abcdefghijk"
	authForm := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"scope":                 {"mcp:review offline_access"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"subject":               {"chatgpt-dot"},
		"state":                 {"st-gpt"},
	}
	authReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp/oauth/authorize", strings.NewReader(authForm.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	authReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	authReq.Header.Set("Authorization", "Bearer "+testAdminTok)
	authResp, err := noRedir.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	authResp.Body.Close()
	loc, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil || authResp.StatusCode != http.StatusFound {
		t.Fatalf("unexpected authorize redirect: %d %q %v", authResp.StatusCode, authResp.Header.Get("Location"), err)
	}
	code := loc.Query().Get("code")
	basicHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":"))

	postToken := func(form url.Values, authHeader string) (int, map[string]any) {
		t.Helper()
		req, rerr := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp/oauth/token", strings.NewReader(form.Encode()))
		if rerr != nil {
			t.Fatal(rerr)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, derr := noRedir.Do(req)
		if derr != nil {
			t.Fatal(derr)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	assertOAuthTokenRejections(t, postToken, clientID, code, verifier, basicHeader)

	st, tokData := postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_verifier": {verifier},
	}, basicHeader)
	if st != http.StatusOK {
		t.Fatalf("Basic Auth token exchange failed: %d %v", st, tokData)
	}
	accessTok := mustStr(t, tokData["access_token"])
	refreshTok := mustStr(t, tokData["refresh_token"])

	var usedAt *time.Time
	if err := sdb.QueryRow(t.Context(), `SELECT used_at FROM ai_mcp_oauth_codes WHERE code_hash=$1`, sha256Bytes([]byte(code))).Scan(&usedAt); err != nil || usedAt == nil {
		t.Fatalf("expected oauth code marked used, usedAt=%v err=%v", usedAt, err)
	}
	if st2, body := postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://chatgpt.com/connector_platform_oauth_redirect"},
		"code_verifier": {verifier},
	}, basicHeader); st2 != http.StatusBadRequest || body["error_description"] != "code_already_used" {
		t.Fatalf("expected code_already_used, got %d %v", st2, body)
	}

	stRef, refData := postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshTok}}, basicHeader)
	if stRef != http.StatusOK || mustStr(t, refData["access_token"]) == accessTok {
		t.Fatalf("Basic Auth refresh failed: %d %v", stRef, refData)
	}
	rotatedTok := mustStr(t, refData["access_token"])

	assertMCPChallengeAndRedactedLogs(t, srv.URL, rotatedTok, &logBuf,
		[]string{code, verifier, accessTok, refreshTok, rotatedTok, strings.TrimPrefix(basicHeader, "Basic "), "kmcp_at_invalidtokenvalue1234"})
}

func assertOAuthTokenRejections(t *testing.T, postToken func(url.Values, string) (int, map[string]any), clientID, code, verifier, basicHeader string) {
	t.Helper()
	const cbURI = "https://chatgpt.com/connector_platform_oauth_redirect"
	cases := []struct {
		name string
		form url.Values
		auth string
		want string
	}{
		{
			name: "client_id_mismatch",
			form: url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {cbURI}, "code_verifier": {verifier}},
			auth: "Basic " + base64.StdEncoding.EncodeToString([]byte("wrong-client:")),
			want: "client_id_mismatch",
		},
		{
			name: "conflicting_client_id",
			form: url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {cbURI}, "code_verifier": {verifier}},
			auth: "Basic " + base64.StdEncoding.EncodeToString([]byte("other-client:")),
			want: "conflicting_client_id",
		},
		{
			name: "redirect_uri_mismatch",
			form: url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://evil.example/cb"}, "code_verifier": {verifier}},
			auth: basicHeader,
			want: "redirect_uri_mismatch",
		},
		{
			name: "resource_mismatch",
			form: url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {cbURI}, "resource": {"https://other.example/mcp"}, "code_verifier": {verifier}},
			auth: basicHeader,
			want: "resource does not match MCP endpoint",
		},
		{
			name: "pkce_mismatch",
			form: url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {cbURI}, "code_verifier": {"wrong-verifier"}},
			auth: basicHeader,
			want: "pkce_mismatch",
		},
	}
	for _, tc := range cases {
		if st, body := postToken(tc.form, tc.auth); st != http.StatusBadRequest || body["error_description"] != tc.want {
			t.Fatalf("%s: expected %q, got %d %v", tc.name, tc.want, st, body)
		}
	}
}

func assertMCPChallengeAndRedactedLogs(t *testing.T, baseURL, rotatedTok string, logBuf *syncLogBuffer, secrets []string) {
	t.Helper()
	badMCPReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	badMCPReq.Header.Set("Authorization", "Bearer kmcp_at_invalidtokenvalue1234")
	badMCPReq.Header.Set("Content-Type", "application/json")
	badMCPResp, err := http.DefaultClient.Do(badMCPReq)
	if err != nil {
		t.Fatal(err)
	}
	badMCPResp.Body.Close()
	if badMCPResp.StatusCode != http.StatusUnauthorized || !strings.Contains(badMCPResp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("expected invalid_token challenge, got %d %q", badMCPResp.StatusCode, badMCPResp.Header.Get("WWW-Authenticate"))
	}

	initReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	if err != nil {
		t.Fatal(err)
	}
	initReq.Header.Set("Authorization", "Bearer "+rotatedTok)
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatal(err)
	}
	var initBody map[string]any
	_ = json.NewDecoder(initResp.Body).Decode(&initBody)
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK || mustMap(t, initBody["result"])["protocolVersion"] != mcp.ProtocolVersion202506 {
		t.Fatalf("expected initialize 2025-06-18 success, got %d %v", initResp.StatusCode, initBody)
	}

	logs := logBuf.String()
	for _, want := range []string{"stage=oauth_token", "reason=client_id_mismatch", "reason=conflicting_client_id", "reason=redirect_uri_mismatch", "reason=resource_mismatch", "reason=pkce_mismatch", "reason=code_already_used", "stage=mcp_auth", "reason=invalid_or_expired_token", "stage=mcp_initialize"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected log fragment %q in:\n%s", want, logs)
		}
	}
	for _, secret := range secrets {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret leaked in logs (%q):\n%s", secret, logs)
		}
	}
}
