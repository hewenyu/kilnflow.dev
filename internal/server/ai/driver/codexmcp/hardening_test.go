package codexmcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func newTestDriver(t *testing.T) (*Driver, *http.ServeMux, *store.DB, *fakeBrowserAuth) {
	t.Helper()
	pool := pgtest.Pool(t)
	db := store.New(pool)
	aiSvc := ai.New(ai.Config{PublicURL: "https://kiln.example.com"}, ai.Deps{
		DB: db, Outbox: outbox.NewWriter(false), Hub: notify.NewHub(),
	})
	auth := &fakeBrowserAuth{loggedIn: true, login: "alice", csrf: "csrf-123"}
	drv := New(Config{
		PublicURL:     "https://kiln.example.com",
		StaticToken:   "static-secret-token-123456",
		MasterKey:     bytes.Repeat([]byte{0x22}, secretbox.KeySize),
		AllowLoopback: true,
	}, Deps{DB: db, AI: aiSvc, Outbox: outbox.NewWriter(false), BrowserAuth: auth})
	aiSvc.RegisterDriver(drv)
	mux := http.NewServeMux()
	drv.RegisterRoutes(mux)
	return drv, mux, db, auth
}

func TestOAuthRegisterClientCapAndNameLimitAndDeny(t *testing.T) {
	t.Parallel()
	_, mux, db, _ := newTestDriver(t)

	tooLong := `{"client_name":"` + strings.Repeat("a", maxClientNameRunes+1) + `","redirect_uris":["http://127.0.0.1:9000/cb"]}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(tooLong)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超长 client_name 应返回 400，实际 %d", rec.Code)
	}

	var firstClientID string
	for i := range maxOAuthClients {
		body := fmt.Sprintf(`{"client_name":"c-%d","redirect_uris":["http://127.0.0.1:9000/cb"]}`, i)
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(body)))
		if r.Code != http.StatusCreated {
			t.Fatalf("注册第 %d 个客户端失败：%d %s", i, r.Code, r.Body.String())
		}
		var out struct {
			ClientID string `json:"client_id"`
		}
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		if i == 0 {
			firstClientID = out.ClientID
		}
		if _, err := db.Exec(t.Context(), `INSERT INTO ai_cloud_oauth_grants (client_id, code_hash, redirect_uri, code_challenge, code_expires_at, resource, scope)
			VALUES ($1, decode(lpad(to_hex($2::int), 64, '0'), 'hex'), 'http://127.0.0.1:9000/cb', 'ch', now() + interval '10 minute', 'https://kiln.example.com/mcp', 'kiln.ai.review')`,
			out.ClientID, i+1); err != nil {
			t.Fatal(err)
		}
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"overflow","redirect_uris":["http://127.0.0.1:9000/cb"]}`)))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("所有客户端都有活跃授权时超出上限应返回 429，实际 %d %s", rec.Code, rec.Body.String())
	}

	if _, err := db.Exec(t.Context(), `DELETE FROM ai_cloud_oauth_grants WHERE client_id=$1`, firstClientID); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"replacement","redirect_uris":["http://127.0.0.1:9000/cb"]}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("回收过期无授权客户端后应允许注册，实际 %d %s", rec.Code, rec.Body.String())
	}

	form := url.Values{
		"csrf":                  {"csrf-123"},
		"decision":              {"deny"},
		"client_id":             {firstClientID},
		"redirect_uri":          {"http://127.0.0.1:9000/cb"},
		"code_challenge":        {pkceChallenge("verifier-123456")},
		"code_challenge_method": {"S256"},
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("decision=deny 应返回 403，实际 %d", rec.Code)
	}
}

func TestWebhookSubscribeValidationAndAutoRevoke(t *testing.T) {
	t.Parallel()
	drv, _, db, _ := newTestDriver(t)

	status := http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)

	secret := "whsec_" + "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoxMjM0NTY="
	if _, err := drv.Subscribe(t.Context(), mcp.SubscribeRequest{
		Name:      EventReviewReady,
		Arguments: json.RawMessage(`{"unknown":true}`),
		Delivery:  mcp.DeliveryTarget{Mode: "webhook", URL: srv.URL, Secret: secret},
	}); err == nil {
		t.Fatal("未知订阅参数应被 ValidateSchema 拒绝")
	}

	sub, err := drv.Subscribe(t.Context(), mcp.SubscribeRequest{
		Name:      EventReviewReady,
		Arguments: json.RawMessage(`{"repo":"acme/demo"}`),
		Delivery:  mcp.DeliveryTarget{Mode: "webhook", URL: srv.URL, Secret: secret},
	})
	if err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(webhookOutboxPayload{
		SubscriptionID: sub.ID,
		EventID:        "evt_1",
		EventName:      EventReviewReady,
		Body:           []byte(`{"event":"review.ready"}`),
	})
	for i := 1; i < maxWebhookFailures; i++ {
		if err := drv.HandleWebhookOutbox(t.Context(), payload); err == nil {
			t.Fatalf("第 %d 次失败应返回错误", i)
		}
	}
	var state string
	var failures int
	if err := db.QueryRow(t.Context(), `SELECT state, failure_count FROM ai_cloud_subscriptions WHERE id=$1`, sub.ID).Scan(&state, &failures); err != nil {
		t.Fatal(err)
	}
	if state != "active" || failures != maxWebhookFailures-1 {
		t.Fatalf("达阈值前应保持 active：state=%s failures=%d", state, failures)
	}

	status = http.StatusOK
	if err := drv.HandleWebhookOutbox(t.Context(), payload); err != nil {
		t.Fatalf("成功后应清空 failure_count：%v", err)
	}
	if err := db.QueryRow(t.Context(), `SELECT failure_count FROM ai_cloud_subscriptions WHERE id=$1`, sub.ID).Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if failures != 0 {
		t.Fatalf("投递成功后 failure_count 应归零，实际 %d", failures)
	}

	status = http.StatusInternalServerError
	for i := 1; i < maxWebhookFailures; i++ {
		_ = drv.HandleWebhookOutbox(t.Context(), payload)
	}
	if err := drv.HandleWebhookOutbox(t.Context(), payload); err != nil {
		t.Fatalf("达到阈值自动禁用时应返回 nil 停止 outbox 重试：%v", err)
	}
	if err := db.QueryRow(t.Context(), `SELECT state, failure_count FROM ai_cloud_subscriptions WHERE id=$1`, sub.ID).Scan(&state, &failures); err != nil {
		t.Fatal(err)
	}
	if state != "revoked" || failures != maxWebhookFailures {
		t.Fatalf("达到连续失败上限后应自动置为 revoked：state=%s failures=%d", state, failures)
	}
}

func TestHandbookIncludesReportSchema(t *testing.T) {
	t.Parallel()
	hb := handbookText()
	if !strings.Contains(hb, aireport.Schema()) {
		t.Fatal("review handbook 应包含完整 aireport.Schema()")
	}
}
