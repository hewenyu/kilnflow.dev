package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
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
