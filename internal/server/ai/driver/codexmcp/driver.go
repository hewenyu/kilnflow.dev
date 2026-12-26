package codexmcp

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	DriverName      = "codex-cloud"
	ProtocolVersion = "2025-11-25"
	ScopeReview     = "kiln.ai.review"
	HandbookURI     = "kiln://mcp/review-handbook/v1"
	KindWebhook     = "ai.mcp_webhook"

	EventReviewReady     = "review.ready"
	EventReviewCancelled = "review.cancelled"

	defaultCodeTTL    = 5 * time.Minute
	defaultAccessTTL  = 24 * time.Hour
	defaultRefreshTTL = 30 * 24 * time.Hour
)

type BrowserAuth interface {
	AdminBrowserSession(r *http.Request) (login, csrf string, ok bool, err error)
	LoginRedirectURL(next string) string
}

type Config struct {
	PublicURL     string
	StaticToken   string
	MasterKey     []byte
	AllowLoopback bool
}

type Deps struct {
	DB          *store.DB
	AI          *ai.Service
	Outbox      *outbox.Writer
	BrowserAuth BrowserAuth
	HTTPClient  *http.Client
	Log         *slog.Logger
	Now         func() time.Time
}

type Driver struct {
	cfg    Config
	db     *store.DB
	ai     *ai.Service
	outbox *outbox.Writer
	auth   BrowserAuth
	http   *http.Client
	log    *slog.Logger
	nowFn  func() time.Time
}

func New(cfg Config, d Deps) *Driver {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	nowFn := d.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	client := d.HTTPClient
	if client == nil {
		client = mcp.NewWebhookClient(cfg.AllowLoopback)
	}
	return &Driver{
		cfg:    cfg,
		db:     d.DB,
		ai:     d.AI,
		outbox: d.Outbox,
		auth:   d.BrowserAuth,
		http:   client,
		log:    log,
		nowFn:  nowFn,
	}
}

func (d *Driver) Name() string { return DriverName }

func (d *Driver) now() time.Time { return d.nowFn().UTC() }

func (d *Driver) publicBase() string {
	return strings.TrimRight(d.cfg.PublicURL, "/")
}

func (d *Driver) resourceURL() string {
	return d.publicBase() + "/mcp"
}

func (d *Driver) RegisterRoutes(mux *http.ServeMux) {
	srv := mcp.NewServer(mcp.ServerConfig{
		Name:         "kiln-cloud-review",
		Version:      ProtocolVersion,
		Instructions: "使用 acquire_review 领取任务，bind_review_session 绑定会话，get_review_status 检查是否取消，submit_review 提交 aireport v2 结果。",
		Events:       d,
	})
	d.registerMCP(srv)

	mux.HandleFunc("/mcp", d.authMiddleware(srv))
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", d.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", d.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", d.handleAuthServerMetadata)
	mux.HandleFunc("GET /.well-known/openid-configuration", d.handleAuthServerMetadata)

	for _, prefix := range []string{"/oauth", "/mcp/oauth"} {
		mux.HandleFunc("POST "+prefix+"/register", d.handleOAuthRegister)
		mux.HandleFunc("GET "+prefix+"/authorize", d.handleOAuthAuthorizeGet)
		mux.HandleFunc("POST "+prefix+"/authorize", d.handleOAuthAuthorizePost)
		mux.HandleFunc("POST "+prefix+"/token", d.handleOAuthToken)
	}
}

func (d *Driver) authMiddleware(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		tok = strings.TrimSpace(tok)
		if !ok || tok == "" {
			d.writeUnauthorized(w)
			return
		}
		if d.cfg.StaticToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(d.cfg.StaticToken)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if err := d.verifyAccessToken(r.Context(), tok); err != nil {
			d.writeUnauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (d *Driver) writeUnauthorized(w http.ResponseWriter) {
	meta := d.publicBase() + "/.well-known/oauth-protected-resource"
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, meta, ScopeReview))
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func sha256Sum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func handbookText() string {
	return `# Kiln Cloud Review Handbook (v1)

1. 调用 acquire_review(idempotency_key, repo?) 领取待审计任务；action == "idle" 表示暂无任务。
2. 启动云端只读审计会话后立即调用 bind_review_session(run_id, epoch, session_id, session_url?)。
3. 过程中可调用 get_review_status(run_id, epoch)；若 cancelled 为 true，停止执行。
4. 完成后调用 submit_review(run_id, epoch, outcome="report", report=<aireport v2 JSON，不含 version 字段>)；若无法完成则传 outcome="failed" 和 reason。

## Report JSON Schema (aireport v2)

` + "```json\n" + aireport.Schema() + "\n```\n"
}
