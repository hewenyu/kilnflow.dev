package cloudreview

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const newPrincipalOption = "__new__"

var subjectSlugRE = regexp.MustCompile(`[^a-z0-9]+`)

func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mcpSrv := mcp.NewServer(mcp.ServerConfig{
		Name:         "kiln-cloud-review",
		Version:      ProtocolVersion,
		Instructions: FirstWakeInstructions,
		Events:       s,
		OnRPC:        s.observeMCPRPC,
	})
	s.RegisterMCP(mcpSrv)

	mux.HandleFunc("/mcp", s.authMiddleware(mcpSrv))
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("GET /.well-known/openid-configuration", s.handleAuthServerMetadata)
	mux.HandleFunc("POST /mcp/oauth/register", s.handleOAuthRegister)
	mux.HandleFunc("GET /mcp/oauth/authorize", s.handleOAuthAuthorizeGet)
	mux.HandleFunc("POST /mcp/oauth/authorize", s.handleOAuthAuthorizePost)
	mux.HandleFunc("POST /mcp/oauth/token", s.handleOAuthToken)
	mux.HandleFunc("/mcp/uploads/{slot}", s.handleUpload)

	mux.HandleFunc("GET /mcp/admin/principals", s.adminOnly(s.handleAdminListPrincipals))
	mux.HandleFunc("POST /mcp/admin/principals", s.adminOnly(s.handleAdminCreatePrincipal))
	mux.HandleFunc("POST /mcp/admin/principals/{subject}/environments", s.adminOnly(s.handleAdminUpdatePrincipalEnvironments))
	mux.HandleFunc("POST /mcp/admin/principals/{subject}/revoke", s.adminOnly(s.handleAdminRevokePrincipal))
	mux.HandleFunc("POST /mcp/admin/tasks", s.adminOnly(s.handleAdminEnqueueTask))
	mux.HandleFunc("POST /mcp/admin/tasks/{id}/cancel", s.adminOnly(s.handleAdminCancelTask))
	mux.HandleFunc("POST /mcp/admin/tasks/{id}/rerun", s.adminOnly(s.handleAdminRerunTask))
	mux.HandleFunc("GET /mcp/admin/tasks/{id}", s.adminOnly(s.handleAdminGetTask))
	mux.HandleFunc("POST /mcp/admin/sweep", s.adminOnly(s.handleAdminSweep))
}

func (s *Service) observeMCPRPC(ctx context.Context, method string, rpcErr *mcp.RPCError) {
	subj := ""
	if p, err := principalFromContext(ctx); err == nil {
		subj = p.Subject
	}
	if rpcErr != nil {
		s.log.Warn("cloudreview mcp rpc failed",
			"stage", "mcp_rpc",
			"rpc_method", method,
			"rpc_code", rpcErr.Code,
			"reason", mcp.ScrubSecretText(rpcErr.Message),
			"subject", subj,
		)
		return
	}
	if method == "initialize" {
		s.log.Info("cloudreview mcp initialize", "stage", "mcp_initialize", "subject", subj)
	}
}

func (s *Service) publicBase() string {
	return strings.TrimRight(s.cfg.PublicURL, "/")
}

func (s *Service) authMiddleware(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.TrimSpace(tok) == "" {
			s.writeUnauthorized(w, false)
			return
		}
		p, err := s.authenticateToken(r.Context(), strings.TrimSpace(tok))
		if err != nil {
			s.log.Warn("cloudreview mcp auth failed", "stage", "mcp_auth", "reason", "invalid_or_expired_token", "http_method", r.Method)
			s.writeUnauthorized(w, true)
			return
		}
		next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
}

func (s *Service) writeUnauthorized(w http.ResponseWriter, invalidToken bool) {
	meta := s.publicBase() + "/.well-known/oauth-protected-resource"
	if invalidToken {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="invalid_token", resource_metadata="%s", scope="%s"`, meta, ScopeReview))
	} else {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, meta, ScopeReview))
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (s *Service) authenticateToken(ctx context.Context, rawToken string) (*Principal, error) {
	hash := sha256Bytes([]byte(rawToken))
	now := s.now()
	var (
		p      Principal
		envRaw []byte
	)
	err := s.db.QueryRow(ctx, `SELECT id, subject, name, scopes, allowed_repos, environments
		FROM ai_mcp_principals WHERE token_hash=$1 AND state='active'`, hash).
		Scan(&p.ID, &p.Subject, &p.Name, &p.Scopes, &p.AllowedRepos, &envRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.db.QueryRow(ctx, `SELECT p.id, p.subject, p.name, p.scopes, p.allowed_repos, p.environments
			FROM ai_mcp_tokens t
			JOIN ai_mcp_principals p ON p.id=t.principal_id
			WHERE t.token_hash=$1 AND t.revoked_at IS NULL AND t.expires_at > $2
			  AND t.resource=$3 AND p.state='active'`, hash, now, s.publicBase()+"/mcp").
			Scan(&p.ID, &p.Subject, &p.Name, &p.Scopes, &p.AllowedRepos, &envRaw)
	}
	if err != nil {
		return nil, err
	}
	p.Environments = map[string]EnvBinding{}
	if len(envRaw) > 0 {
		_ = json.Unmarshal(envRaw, &p.Environments)
	}
	_, _ = s.db.Exec(ctx, `UPDATE ai_mcp_principals SET last_used_at=$2 WHERE id=$1`, p.ID, now)
	return &p, nil
}

func normalizeEnvironments(envs map[string]EnvBinding) map[string]EnvBinding {
	normEnvs := map[string]EnvBinding{}
	for k, v := range envs {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		envID := strings.TrimSpace(v.EnvironmentID)
		if envID == "" {
			continue
		}
		normEnvs[key] = EnvBinding{EnvironmentID: envID, Workdir: strings.TrimSpace(v.Workdir)}
	}
	return normEnvs
}

func hasUsableEnvironment(envs map[string]EnvBinding) bool {
	for _, b := range envs {
		if strings.TrimSpace(b.EnvironmentID) != "" {
			return true
		}
	}
	return false
}

func (s *Service) CreatePrincipal(ctx context.Context, subject, name string, allowedRepos []string, envs map[string]EnvBinding) (int64, string, error) {
	subject = strings.TrimSpace(subject)
	name = strings.TrimSpace(name)
	if subject == "" || name == "" {
		return 0, "", errors.New("subject and name are required")
	}
	tok := "kmcp_" + randtoken.New(24)
	normEnvs := normalizeEnvironments(envs)
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO ai_mcp_principals (subject, name, token_hash, scopes, allowed_repos, environments, state, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,'active',$7)
		RETURNING id`,
		subject, name, sha256Bytes([]byte(tok)), []string{ScopeReview}, nonNilSlice(allowedRepos), mustJSON(normEnvs), s.now(),
	).Scan(&id)
	return id, tok, err
}

func (s *Service) UpdatePrincipalEnvironments(ctx context.Context, subject string, envs map[string]EnvBinding) error {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return errors.New("subject is required")
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		var envRaw []byte
		if err := tx.QueryRow(ctx, `SELECT environments FROM ai_mcp_principals WHERE subject=$1 AND state='active' FOR UPDATE`, subject).Scan(&envRaw); err != nil {
			return err
		}
		merged := map[string]EnvBinding{}
		if len(envRaw) > 0 {
			_ = json.Unmarshal(envRaw, &merged)
		}
		for k, v := range envs {
			key := strings.ToLower(strings.TrimSpace(k))
			if key == "" {
				continue
			}
			envID := strings.TrimSpace(v.EnvironmentID)
			if envID == "" {
				delete(merged, key)
				continue
			}
			merged[key] = EnvBinding{EnvironmentID: envID, Workdir: strings.TrimSpace(v.Workdir)}
		}
		_, err := tx.Exec(ctx, `UPDATE ai_mcp_principals SET environments=$2 WHERE subject=$1 AND state='active'`, subject, mustJSON(merged))
		return err
	})
}

type PrincipalSummary struct {
	ID             int64                 `json:"id"`
	Subject        string                `json:"subject"`
	Name           string                `json:"name"`
	State          string                `json:"state"`
	Scopes         []string              `json:"scopes"`
	Environments   map[string]EnvBinding `json:"environments"`
	ExecutionReady bool                  `json:"execution_ready"`
	CreatedAt      string                `json:"created_at"`
	LastUsedAt     string                `json:"last_used_at,omitempty"`
}

func (s *Service) ListPrincipals(ctx context.Context) ([]PrincipalSummary, error) {
	rows, err := s.db.Query(ctx, `SELECT id, subject, name, state, scopes, environments, created_at, last_used_at
		FROM ai_mcp_principals ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PrincipalSummary{}
	for rows.Next() {
		var (
			item     PrincipalSummary
			envRaw   []byte
			created  time.Time
			lastUsed *time.Time
		)
		if err := rows.Scan(&item.ID, &item.Subject, &item.Name, &item.State, &item.Scopes, &envRaw, &created, &lastUsed); err != nil {
			return nil, err
		}
		item.Environments = map[string]EnvBinding{}
		if len(envRaw) > 0 {
			_ = json.Unmarshal(envRaw, &item.Environments)
		}
		item.ExecutionReady = item.State == "active" && hasUsableEnvironment(item.Environments)
		item.CreatedAt = created.UTC().Format(time.RFC3339)
		if lastUsed != nil {
			item.LastUsedAt = lastUsed.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Service) RevokePrincipal(ctx context.Context, subject string) error {
	now := s.now()
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		var pid int64
		if err := tx.QueryRow(ctx, `UPDATE ai_mcp_principals SET state='revoked', revoked_at=$2 WHERE subject=$1 RETURNING id`, subject, now).Scan(&pid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_mcp_tokens SET revoked_at=$2 WHERE principal_id=$1 AND revoked_at IS NULL`, pid, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM ai_mcp_oauth_codes WHERE principal_id=$1 AND used_at IS NULL`, pid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_mcp_subscriptions SET state='revoked', updated_at=$2 WHERE principal_id=$1 AND state='active'`, pid, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_mcp_deliveries d SET state='dead', last_error='principal_revoked', updated_at=$2
			FROM ai_mcp_subscriptions s
			WHERE d.subscription_id=s.id AND s.principal_id=$1 AND d.state='pending'`, pid, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_acquire_refs SET invalidated=true
			WHERE principal_id=$1 AND attempt_id IS NULL`, pid); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT t.id, t.current_attempt_id
			FROM ai_cloud_tasks t
			JOIN ai_cloud_attempts a ON a.id=t.current_attempt_id
			WHERE a.principal_id=$1 AND t.state='running' AND a.phase IN ('starting','running')
			ORDER BY t.id FOR UPDATE`, pid)
		if err != nil {
			return err
		}
		type activePair struct{ taskID, attemptID int64 }
		pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (activePair, error) {
			var p activePair
			err := r.Scan(&p.taskID, &p.attemptID)
			return p, err
		})
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
				SET state='failed', state_reason='principal_revoked', finished_at=$2, updated_at=$2
				WHERE id=$1 AND state='running' AND current_attempt_id=$3`, pair.taskID, now, pair.attemptID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
				SET phase='failed', launch_granted=false, failure_stage='auth', failure_code='principal_revoked',
				    failure_message='principal revoked while attempt active', quota_leak_warned=true, finished_at=$2
				WHERE id=$1 AND phase IN ('starting','running')`, pair.attemptID, now); err != nil {
				return err
			}
		}
		if len(pairs) > 0 {
			return s.notifyIfNextReadyTx(ctx, tx, now)
		}
		return nil
	})
}

func (s *Service) handleProtectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	base := s.publicBase()
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"scopes_supported":         []string{ScopeReview},
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Service) handleAuthServerMetadata(w http.ResponseWriter, _ *http.Request) {
	base := s.publicBase()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                 base,
		"authorization_endpoint": base + "/mcp/oauth/authorize",
		"token_endpoint":         base + "/mcp/oauth/token",
		"registration_endpoint":  base + "/mcp/oauth/register",
		"authorization_response_iss_parameter_supported": true,
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               []string{ScopeReview},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"response_types_supported":                       []string{"code"},
	})
}

func validRedirectURI(ru string) bool {
	if ru == "" || strings.Contains(ru, "#") {
		return false
	}
	u, err := url.Parse(ru)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	return false
}

func (s *Service) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || len(req.RedirectURIs) == 0 {
		s.log.Warn("cloudreview oauth register failed", "stage", "oauth_register", "reason", "invalid_client_metadata")
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata"})
		return
	}
	for _, ru := range req.RedirectURIs {
		if !validRedirectURI(ru) {
			s.log.Warn("cloudreview oauth register failed", "stage", "oauth_register", "reason", "invalid_redirect_uri")
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_redirect_uri"})
			return
		}
	}
	clientID := "cli_" + randtoken.New(16)
	if _, err := s.db.Exec(r.Context(), `INSERT INTO ai_mcp_oauth_clients (client_id, client_name, redirect_uris, created_at)
		VALUES ($1,$2,$3,$4)`, clientID, req.ClientName, req.RedirectURIs, s.now()); err != nil {
		s.log.Error("cloudreview oauth register failed", "stage", "oauth_register", "reason", "db_error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error"})
		return
	}
	s.log.Info("cloudreview oauth client registered", "stage", "oauth_register", "client_id", clientID, "client_name", req.ClientName, "redirect_count", len(req.RedirectURIs))
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  clientID,
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

type oauthPrincipalOption struct {
	Subject    string
	Name       string
	EnvSummary string
}

type oauthConsentView struct {
	AdminLogin   string
	ClientName   string
	ClientID     string
	RedirectURI  string
	Resource     string
	Scope        string
	Challenge    string
	Method       string
	State        string
	CSRFToken    string
	Principals   []oauthPrincipalOption
	ErrorMessage string
	LoginLink    string
}

var oauthConsentTpl = template.Must(template.New("oauth-consent").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>授权 MCP Cloud Review</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;background:#f6f8fa;color:#1f2328;margin:0;padding:32px 16px}
.card{max-width:560px;margin:0 auto;background:#fff;border:1px solid #d0d7de;border-radius:8px;padding:24px}
h1{font-size:20px;margin:0 0 12px}
.meta{background:#f6f8fa;border:1px solid #d0d7de;border-radius:6px;padding:12px;font-size:13px;margin:16px 0;word-break:break-all}
.meta div{margin:4px 0}
label{display:block;font-weight:600;margin:14px 0 6px;font-size:14px}
select,input[type=text]{width:100%;box-sizing:border-box;padding:8px;border:1px solid #d0d7de;border-radius:6px;font-size:14px;background:#fff}
.hint{font-size:12px;color:#57606a;margin:6px 0 0;line-height:1.5}
.info{background:#ddf4ff;border:1px solid #54aeff66;border-radius:6px;padding:12px;font-size:13px;margin:12px 0;line-height:1.5}
.err{background:#ffebe9;border:1px solid #ff818266;border-radius:6px;padding:12px;font-size:13px;margin:12px 0;color:#82071e}
details{margin-top:14px;border:1px solid #d0d7de;border-radius:6px;padding:10px 12px}
summary{cursor:pointer;font-size:13px;font-weight:600}
.actions{display:flex;gap:12px;margin-top:20px}
button{padding:8px 16px;border-radius:6px;border:1px solid #d0d7de;font-size:14px;cursor:pointer}
.primary{background:#1f883d;color:#fff;border-color:#1f883d}
a.btn{display:inline-block;margin-top:12px;padding:8px 14px;border-radius:6px;border:1px solid #d0d7de;text-decoration:none;color:#1f2328;font-size:14px}
</style>
</head>
<body>
<div class="card">
<h1>授权 Dot / Codex Cloud 连接 Kiln</h1>
{{if .ErrorMessage}}
<div class="err">{{.ErrorMessage}}</div>
{{if .LoginLink}}<a class="btn" href="{{.LoginLink}}">切换管理员账号登录</a>{{end}}
{{else}}
<p>当前管理员：<strong>{{.AdminLogin}}</strong></p>
<div class="meta">
<div><strong>客户端：</strong>{{.ClientName}}（<code>{{.ClientID}}</code>）</div>
<div><strong>回调地址：</strong><code>{{.RedirectURI}}</code></div>
<div><strong>目标资源：</strong><code>{{.Resource}}</code></div>
<div><strong>权限范围：</strong><code>{{.Scope}}</code>（仅只读演练审计端点）</div>
</div>
<div class="info">
批准后客户端将以 <code>mcp:review</code> 权限接入 <code>/mcp</code>，直接接收并执行 Kiln Server 派发的只读审计任务（不要求逐仓白名单）。
<br>OAuth 连接成功不代表云执行环境已就绪：启动云会话前需绑定 Codex Cloud <code>environment_id</code>（可在下方填写默认环境 ID，或之后调用 <code>POST /mcp/admin/principals/{subject}/environments</code> 按仓库或 <code>*</code> 绑定）。
</div>
<form method="post" action="/mcp/oauth/authorize">
<input type="hidden" name="client_id" value="{{.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
<input type="hidden" name="resource" value="{{.Resource}}">
<input type="hidden" name="response_type" value="code">
<input type="hidden" name="code_challenge" value="{{.Challenge}}">
<input type="hidden" name="code_challenge_method" value="{{.Method}}">
<input type="hidden" name="state" value="{{.State}}">
<input type="hidden" name="scope" value="{{.Scope}}">
<input type="hidden" name="csrf" value="{{.CSRFToken}}">
{{if .Principals}}
<label for="subject">选择授权的连接身份</label>
<select id="subject" name="subject" required>
{{range .Principals}}
<option value="{{.Subject}}">{{.Name}} ({{.Subject}}) — {{.EnvSummary}}</option>
{{end}}
<option value="__new__">+ 新建连接身份</option>
</select>
<details>
<summary>新建连接身份的可选设置（上方选择“+ 新建连接身份”时生效）</summary>
<label for="principal_name">连接身份名称</label>
<input id="principal_name" type="text" name="principal_name" value="{{.ClientName}}" maxlength="100">
<label for="environment_id">默认云环境 ID（可选）</label>
<input id="environment_id" type="text" name="environment_id" placeholder="例如 env_xxx" maxlength="200">
<label for="workdir">工作目录（可选）</label>
<input id="workdir" type="text" name="workdir" placeholder="例如 /workspace" maxlength="300">
</details>
{{else}}
<input type="hidden" name="subject" value="__new__">
<p class="hint">当前尚无可用连接身份，点击「批准连接」将自动新建并完成授权。</p>
<label for="principal_name">连接身份名称</label>
<input id="principal_name" type="text" name="principal_name" value="{{.ClientName}}" maxlength="100">
<label for="environment_id">默认云环境 ID（可选）</label>
<input id="environment_id" type="text" name="environment_id" placeholder="例如 env_xxx" maxlength="200">
<p class="hint">可先留空完成 OAuth 连接；绑定前执行任务领取会返回 <code>missing_environment_binding</code> 诊断。</p>
<label for="workdir">工作目录（可选）</label>
<input id="workdir" type="text" name="workdir" placeholder="例如 /workspace" maxlength="300">
{{end}}
<div class="actions">
<button type="submit" name="decision" value="approve" class="primary">批准连接</button>
<button type="submit" name="decision" value="deny">拒绝</button>
</div>
</form>
{{end}}
</div>
</body>
</html>`))

func oauthRedirectOrigin(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	origin := u.Scheme + "://" + u.Host
	if strings.ContainsAny(origin, " \t\r\n;,'\"") {
		return ""
	}
	return origin
}

func writeOAuthHTML(w http.ResponseWriter, status int, view oauthConsentView) {
	// Chromium/WebKit 会对表单 POST 返回的 302 跨域回调重定向校验 form-action，这里仅放行自身与已校验的回调 origin。
	formAction := "form-action 'self'"
	if origin := oauthRedirectOrigin(view.RedirectURI); origin != "" {
		formAction += " " + origin
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; "+formAction)
	w.WriteHeader(status)
	_ = oauthConsentTpl.Execute(w, view)
}

func (s *Service) validateOAuthAuthorizeClient(ctx context.Context, clientID, redirectURI string) (string, bool) {
	if clientID == "" || redirectURI == "" {
		return "", false
	}
	var (
		clientName       string
		allowedRedirects []string
	)
	if err := s.db.QueryRow(ctx, `SELECT client_name, redirect_uris FROM ai_mcp_oauth_clients WHERE client_id=$1`, clientID).
		Scan(&clientName, &allowedRedirects); err != nil {
		return "", false
	}
	if !slices.Contains(allowedRedirects, redirectURI) {
		return "", false
	}
	if clientName == "" {
		clientName = clientID
	}
	return clientName, true
}

func validateOAuthScope(scope string) bool {
	if strings.TrimSpace(scope) == "" {
		return true
	}
	for tok := range strings.FieldsSeq(scope) {
		if tok != ScopeReview && tok != "offline_access" {
			return false
		}
	}
	return true
}

func (s *Service) resolveOAuthResource(raw string) (string, bool) {
	want := s.publicBase() + "/mcp"
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" || trimmed == want {
		return want, true
	}
	return "", false
}

func (s *Service) redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, state, errCode string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": errCode})
		return
	}
	vq := u.Query()
	vq.Set("error", errCode)
	vq.Set("iss", s.publicBase())
	if state != "" {
		vq.Set("state", state)
	}
	u.RawQuery = vq.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound) //nolint:gosec // redirectURI 已与已登记客户端的白名单逐字比对
}

func safeLoginRedirect(loginURL string) string {
	if !strings.HasPrefix(loginURL, "/") || strings.HasPrefix(loginURL, "//") {
		return "/login"
	}
	return loginURL
}

func (s *Service) writeOAuthClientError(w http.ResponseWriter, r *http.Request, msg string) {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client", "error_description": msg})
		return
	}
	writeOAuthHTML(w, http.StatusBadRequest, oauthConsentView{ErrorMessage: msg})
}

func (s *Service) handleOAuthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	clientName, ok := s.validateOAuthAuthorizeClient(r.Context(), clientID, redirectURI)
	if !ok {
		s.log.Warn("cloudreview oauth authorize rejected", "stage", "oauth_authorize", "reason", "invalid_client_or_redirect_uri", "client_id", clientID)
		s.writeOAuthClientError(w, r, "无效的 client_id 或未登记的 redirect_uri，已拒绝重定向。")
		return
	}
	state := q.Get("state")
	if rt := q.Get("response_type"); rt != "" && rt != "code" {
		s.log.Warn("cloudreview oauth authorize rejected", "stage", "oauth_authorize", "reason", "unsupported_response_type", "client_id", clientID)
		s.redirectOAuthError(w, r, redirectURI, state, "unsupported_response_type")
		return
	}
	if !validateOAuthScope(q.Get("scope")) {
		s.log.Warn("cloudreview oauth authorize rejected", "stage", "oauth_authorize", "reason", "invalid_scope", "client_id", clientID)
		s.redirectOAuthError(w, r, redirectURI, state, "invalid_scope")
		return
	}
	resource, resOK := s.resolveOAuthResource(q.Get("resource"))
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")
	if method != "S256" || challenge == "" || !resOK {
		reason := "invalid_request"
		if !resOK {
			reason = "resource_mismatch"
		}
		s.log.Warn("cloudreview oauth authorize rejected", "stage", "oauth_authorize", "reason", reason, "client_id", clientID)
		s.redirectOAuthError(w, r, redirectURI, state, "invalid_request")
		return
	}
	adminLogin := "admin"
	csrf := ""
	if s.browserAuth != nil {
		sess, err := s.browserAuth.AdminSession(r)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if sess == nil {
			http.Redirect(w, r, safeLoginRedirect(s.browserAuth.LoginURL(r.URL.RequestURI())), http.StatusSeeOther) //nolint:gosec // safeLoginRedirect 只允许单斜杠开头的站内路径
			return
		}
		if sess.NonAdmin {
			s.log.Warn("cloudreview oauth authorize rejected", "stage", "oauth_authorize", "reason", "non_admin_session", "client_id", clientID, "login", sess.Login)
			writeOAuthHTML(w, http.StatusForbidden, oauthConsentView{
				ErrorMessage: fmt.Sprintf("当前登录账号 %s 不是管理员，无法批准 MCP OAuth 授权。", sess.Login),
				LoginLink:    safeLoginRedirect(s.browserAuth.LoginURL(r.URL.RequestURI())),
			})
			return
		}
		adminLogin = sess.Login
		csrf = sess.CSRFToken
	} else if !s.validAdmin(r) {
		http.Error(w, "admin authorization required", http.StatusUnauthorized)
		return
	}
	rows, err := s.db.Query(r.Context(), `SELECT subject, name, environments FROM ai_mcp_principals WHERE state='active' ORDER BY id`)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	principals, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (oauthPrincipalOption, error) {
		var (
			opt    oauthPrincipalOption
			envRaw []byte
		)
		if serr := row.Scan(&opt.Subject, &opt.Name, &envRaw); serr != nil {
			return oauthPrincipalOption{}, serr
		}
		envs := map[string]EnvBinding{}
		if len(envRaw) > 0 {
			_ = json.Unmarshal(envRaw, &envs)
		}
		if n := countUsableEnvironments(envs); n > 0 {
			opt.EnvSummary = fmt.Sprintf("已绑定 %d 个环境", n)
		} else {
			opt.EnvSummary = "未绑定云环境"
		}
		return opt, nil
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeOAuthHTML(w, http.StatusOK, oauthConsentView{
		AdminLogin:  adminLogin,
		ClientName:  clientName,
		ClientID:    clientID,
		RedirectURI: redirectURI,
		Resource:    resource,
		Scope:       ScopeReview,
		Challenge:   challenge,
		Method:      method,
		State:       state,
		CSRFToken:   csrf,
		Principals:  principals,
	})
}

func countUsableEnvironments(envs map[string]EnvBinding) int {
	n := 0
	for _, b := range envs {
		if strings.TrimSpace(b.EnvironmentID) != "" {
			n++
		}
	}
	return n
}

func newAutoPrincipalSubject(name string) string {
	slug := strings.Trim(subjectSlugRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if len(slug) > 20 {
		slug = strings.TrimRight(slug[:20], "-")
	}
	if slug == "" {
		slug = "client"
	}
	return "mcp-" + slug + "-" + randtoken.New(6)
}

func (s *Service) authorizePostActor(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.validAdmin(r) {
		return "admin", true
	}
	if s.browserAuth == nil {
		http.Error(w, "admin authorization required", http.StatusUnauthorized)
		return "", false
	}
	sess, err := s.browserAuth.AdminSession(r)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return "", false
	}
	if sess == nil {
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, safeLoginRedirect(s.browserAuth.LoginURL("/")), http.StatusSeeOther)
			return "", false
		}
		http.Error(w, "admin authorization required", http.StatusUnauthorized)
		return "", false
	}
	if sess.NonAdmin {
		http.Error(w, "admin role required", http.StatusForbidden)
		return "", false
	}
	gotCSRF := r.PostFormValue("csrf")
	if sess.CSRFToken == "" || subtle.ConstantTimeCompare([]byte(gotCSRF), []byte(sess.CSRFToken)) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return "", false
	}
	return sess.Login, true
}

func (s *Service) resolveAuthorizePrincipal(r *http.Request, actor, clientName string) (int64, string, error) {
	subject := strings.TrimSpace(r.FormValue("subject"))
	if subject == "" {
		var activeCount int
		if err := s.db.QueryRow(r.Context(), `SELECT count(*) FROM ai_mcp_principals WHERE state='active'`).Scan(&activeCount); err != nil {
			return 0, "", err
		}
		if activeCount != 0 {
			return 0, "", errors.New("invalid_subject")
		}
		subject = newPrincipalOption
	}
	if subject == newPrincipalOption {
		name := strings.TrimSpace(r.FormValue("principal_name"))
		if name == "" {
			name = strings.TrimSpace(clientName)
		}
		if name == "" {
			name = "MCP Reviewer"
		}
		autoSubject := newAutoPrincipalSubject(name)
		var envs map[string]EnvBinding
		if envID := strings.TrimSpace(r.FormValue("environment_id")); envID != "" {
			envs = map[string]EnvBinding{
				"*": {EnvironmentID: envID, Workdir: strings.TrimSpace(r.FormValue("workdir"))},
			}
		}
		pid, _, err := s.CreatePrincipal(r.Context(), autoSubject, name, nil, envs)
		if err != nil {
			return 0, "", err
		}
		_ = store.Audit(r.Context(), s.db, actor, "ai_mcp_principal.create", map[string]any{
			"principal_id": pid,
			"subject":      autoSubject,
			"via":          "oauth_authorize",
		})
		return pid, autoSubject, nil
	}
	var pid int64
	if err := s.db.QueryRow(r.Context(), `SELECT id FROM ai_mcp_principals WHERE subject=$1 AND state='active'`, subject).Scan(&pid); err != nil {
		return 0, "", errors.New("invalid_subject")
	}
	return pid, subject, nil
}

func (s *Service) handleOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "invalid_form")
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	actor, ok := s.authorizePostActor(w, r)
	if !ok {
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "unauthorized_or_csrf")
		return
	}
	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	clientName, valid := s.validateOAuthAuthorizeClient(r.Context(), clientID, redirectURI)
	if !valid {
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "invalid_client", "client_id", clientID)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client"})
		return
	}
	state := r.FormValue("state")
	if r.FormValue("decision") == "deny" {
		_ = store.Audit(r.Context(), s.db, actor, "ai_mcp_oauth.deny", map[string]any{"client_id": clientID})
		s.log.Info("cloudreview oauth authorization denied", "stage", "oauth_authorize_post", "client_id", clientID, "actor", actor)
		s.redirectOAuthError(w, r, redirectURI, state, "access_denied")
		return
	}
	resource, resOK := s.resolveOAuthResource(r.FormValue("resource"))
	challenge := r.FormValue("code_challenge")
	method := r.FormValue("code_challenge_method")
	if !validateOAuthScope(r.FormValue("scope")) {
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "invalid_scope", "client_id", clientID)
		s.redirectOAuthError(w, r, redirectURI, state, "invalid_scope")
		return
	}
	if method != "S256" || challenge == "" || !resOK {
		reason := "invalid_request"
		if !resOK {
			reason = "resource_mismatch"
		}
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", reason, "client_id", clientID)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	pid, subject, err := s.resolveAuthorizePrincipal(r, actor, clientName)
	if err != nil {
		s.log.Warn("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "invalid_subject", "client_id", clientID)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_subject"})
		return
	}
	code := "code_" + randtoken.New(24)
	now := s.now()
	if _, err := s.db.Exec(r.Context(), `INSERT INTO ai_mcp_oauth_codes (
			code_hash, client_id, principal_id, redirect_uri, resource, scope, code_challenge, expires_at, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		sha256Bytes([]byte(code)), clientID, pid, redirectURI, resource, ScopeReview, challenge, now.Add(DefaultOAuthCodeTTL), now); err != nil {
		s.log.Error("cloudreview oauth authorize post failed", "stage", "oauth_authorize_post", "reason", "db_error", "client_id", clientID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error"})
		return
	}
	_ = store.Audit(r.Context(), s.db, actor, "ai_mcp_oauth.authorize", map[string]any{"client_id": clientID, "principal_id": pid, "subject": subject})
	s.log.Info("cloudreview oauth code issued", "stage", "oauth_authorize_post", "client_id", clientID, "principal_id", pid, "subject", subject)
	u, _ := url.Parse(redirectURI)
	vq := u.Query()
	vq.Set("code", code)
	vq.Set("iss", s.publicBase())
	if state != "" {
		vq.Set("state", state)
	}
	u.RawQuery = vq.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

type oauthClientAuth struct {
	clientID string
	hasBasic bool
	hasForm  bool
}

func extractOAuthClientID(r *http.Request) (oauthClientAuth, string) {
	var out oauthClientAuth
	formID := r.FormValue("client_id")
	out.hasForm = formID != ""
	if r.Header.Get("Authorization") != "" {
		basicUser, _, ok := r.BasicAuth()
		if !ok {
			return out, "malformed_authorization_header"
		}
		unesc, err := url.QueryUnescape(basicUser)
		if err != nil {
			return out, "malformed_authorization_header"
		}
		out.hasBasic = true
		if out.hasForm && unesc != "" && unesc != formID {
			return out, "conflicting_client_id"
		}
		out.clientID = unesc
	}
	if out.clientID == "" {
		out.clientID = formID
	}
	return out, ""
}

type tokenErrMeta struct {
	grantType   string
	oauthErr    string
	reason      string
	desc        string
	clientAuth  oauthClientAuth
	hasResource bool
}

func (s *Service) writeOAuthTokenError(w http.ResponseWriter, status int, m tokenErrMeta) {
	s.log.Warn("cloudreview oauth token failed",
		"stage", "oauth_token",
		"grant_type", m.grantType,
		"reason", m.reason,
		"client_id", m.clientAuth.clientID,
		"has_basic_auth", m.clientAuth.hasBasic,
		"has_form_client_id", m.clientAuth.hasForm,
		"has_resource", m.hasResource,
	)
	writeJSON(w, status, map[string]any{"error": m.oauthErr, "error_description": m.desc})
}

func (s *Service) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			oauthErr: "invalid_request", reason: "invalid_form", desc: "invalid form body",
		})
		return
	}
	grantType := r.FormValue("grant_type")
	hasResource := strings.TrimSpace(r.FormValue("resource")) != ""
	clientAuth, authErr := extractOAuthClientID(r)
	if authErr != "" {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: grantType, oauthErr: "invalid_client", reason: authErr, desc: authErr, clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	now := s.now()
	switch grantType {
	case "authorization_code":
		s.handleAuthorizationCodeGrant(w, r, clientAuth, hasResource, now)
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, clientAuth, hasResource, now)
	default:
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: grantType, oauthErr: "unsupported_grant_type", reason: "unsupported_grant_type", desc: "unsupported grant_type", clientAuth: clientAuth, hasResource: hasResource,
		})
	}
}

func (s *Service) handleAuthorizationCodeGrant(w http.ResponseWriter, r *http.Request, clientAuth oauthClientAuth, hasResource bool, now time.Time) {
	code := r.FormValue("code")
	redirectURI := r.FormValue("redirect_uri")
	verifier := r.FormValue("code_verifier")
	if code == "" || verifier == "" {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "authorization_code", oauthErr: "invalid_grant", reason: "missing_code_or_verifier", desc: "code and code_verifier are required", clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	resource, resOK := s.resolveOAuthResource(r.FormValue("resource"))
	if !resOK {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "authorization_code", oauthErr: "invalid_grant", reason: "resource_mismatch", desc: "resource does not match MCP endpoint", clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	var (
		pid          int64
		storedClient string
		scope        string
		failReason   string
	)
	err := s.db.Tx(r.Context(), func(tx pgx.Tx) error {
		var (
			storedRedirect, storedRes, challenge, pState string
			expiresAt                                    time.Time
			usedAt                                       *time.Time
		)
		err := tx.QueryRow(r.Context(), `SELECT c.client_id, c.principal_id, c.redirect_uri, c.resource, c.scope, c.code_challenge, c.expires_at, c.used_at, p.state
			FROM ai_mcp_oauth_codes c
			JOIN ai_mcp_principals p ON p.id=c.principal_id
			WHERE c.code_hash=$1 FOR UPDATE OF c`, sha256Bytes([]byte(code))).
			Scan(&storedClient, &pid, &storedRedirect, &storedRes, &scope, &challenge, &expiresAt, &usedAt, &pState)
		if err != nil || pState != "active" {
			failReason = "code_not_found_or_inactive_principal"
			return errors.New(failReason)
		}
		if usedAt != nil {
			failReason = "code_already_used"
			return errors.New(failReason)
		}
		if now.After(expiresAt) {
			failReason = "code_expired"
			return errors.New(failReason)
		}
		if clientAuth.clientID != "" && storedClient != clientAuth.clientID {
			failReason = "client_id_mismatch"
			return errors.New(failReason)
		}
		if storedRedirect != redirectURI {
			failReason = "redirect_uri_mismatch"
			return errors.New(failReason)
		}
		if storedRes != resource {
			failReason = "resource_mismatch"
			return errors.New(failReason)
		}
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(gotChallenge), []byte(challenge)) != 1 {
			failReason = "pkce_mismatch"
			return errors.New(failReason)
		}
		_, err = tx.Exec(r.Context(), `UPDATE ai_mcp_oauth_codes SET used_at=$2 WHERE code_hash=$1`, sha256Bytes([]byte(code)), now)
		return err
	})
	if err != nil {
		if failReason == "" {
			failReason = "db_error"
		}
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "authorization_code", oauthErr: "invalid_grant", reason: failReason, desc: failReason, clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	s.log.Info("cloudreview oauth token issued", "stage", "oauth_token", "grant_type", "authorization_code", "client_id", storedClient, "principal_id", pid)
	s.issueOAuthTokens(w, r, pid, storedClient, resource, scope, now)
}

func (s *Service) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, clientAuth oauthClientAuth, hasResource bool, now time.Time) {
	rt := r.FormValue("refresh_token")
	if rt == "" {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "refresh_token", oauthErr: "invalid_grant", reason: "missing_refresh_token", desc: "refresh_token is required", clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	resource, resOK := s.resolveOAuthResource(r.FormValue("resource"))
	if !resOK {
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "refresh_token", oauthErr: "invalid_grant", reason: "resource_mismatch", desc: "resource does not match MCP endpoint", clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	var (
		pid          int64
		storedClient string
		scope        string
		failReason   string
	)
	err := s.db.Tx(r.Context(), func(tx pgx.Tx) error {
		var (
			tid               int64
			rExp, revoked     *time.Time
			storedRes, pState string
		)
		err := tx.QueryRow(r.Context(), `SELECT t.id, t.principal_id, t.client_id, t.resource, t.scope, t.refresh_expires_at, t.revoked_at, p.state
			FROM ai_mcp_tokens t
			JOIN ai_mcp_principals p ON p.id=t.principal_id
			WHERE t.refresh_token_hash=$1 FOR UPDATE OF t`, sha256Bytes([]byte(rt))).
			Scan(&tid, &pid, &storedClient, &storedRes, &scope, &rExp, &revoked, &pState)
		if err != nil || pState != "active" {
			failReason = "refresh_not_found_or_inactive_principal"
			return errors.New(failReason)
		}
		if revoked != nil {
			failReason = "refresh_revoked"
			return errors.New(failReason)
		}
		if rExp == nil || now.After(*rExp) {
			failReason = "refresh_expired"
			return errors.New(failReason)
		}
		if storedRes != resource {
			failReason = "resource_mismatch"
			return errors.New(failReason)
		}
		if clientAuth.clientID != "" && storedClient != "" && storedClient != clientAuth.clientID {
			failReason = "client_id_mismatch"
			return errors.New(failReason)
		}
		_, err = tx.Exec(r.Context(), `UPDATE ai_mcp_tokens SET revoked_at=$2 WHERE id=$1`, tid, now)
		return err
	})
	if err != nil {
		if failReason == "" {
			failReason = "db_error"
		}
		s.writeOAuthTokenError(w, http.StatusBadRequest, tokenErrMeta{
			grantType: "refresh_token", oauthErr: "invalid_grant", reason: failReason, desc: failReason, clientAuth: clientAuth, hasResource: hasResource,
		})
		return
	}
	s.log.Info("cloudreview oauth token issued", "stage", "oauth_token", "grant_type", "refresh_token", "client_id", storedClient, "principal_id", pid)
	s.issueOAuthTokens(w, r, pid, storedClient, resource, scope, now)
}

func (s *Service) issueOAuthTokens(w http.ResponseWriter, r *http.Request, pid int64, clientID, resource, scope string, now time.Time) {
	access := "kmcp_at_" + randtoken.New(24)
	refresh := "kmcp_rt_" + randtoken.New(24)
	if _, err := s.db.Exec(r.Context(), `INSERT INTO ai_mcp_tokens (
			principal_id, client_id, token_hash, refresh_token_hash, resource, scope, expires_at, refresh_expires_at, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		pid, clientID, sha256Bytes([]byte(access)), sha256Bytes([]byte(refresh)), resource, scope,
		now.Add(DefaultOAuthTokenTTL), now.Add(DefaultRefreshTokenTTL), now); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(DefaultOAuthTokenTTL / time.Second),
		"refresh_token": refresh,
		"scope":         scope,
	})
}

func (s *Service) validAdmin(r *http.Request) bool {
	if s.cfg.AdminToken == "" {
		return false
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AdminToken)) == 1
}

func (s *Service) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validAdmin(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (s *Service) handleAdminListPrincipals(w http.ResponseWriter, r *http.Request) {
	items, err := s.ListPrincipals(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"principals": items})
}

func (s *Service) handleAdminUpdatePrincipalEnvironments(w http.ResponseWriter, r *http.Request) {
	subj := r.PathValue("subject")
	var req struct {
		Environments map[string]EnvBinding `json:"environments"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.UpdatePrincipalEnvironments(r.Context(), subj, req.Environments); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "active principal not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_mcp_principal.environments", map[string]any{"subject": subj})
	writeJSON(w, http.StatusOK, map[string]any{"subject": subj, "updated": true})
}

func (s *Service) handleAdminCreatePrincipal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Subject      string                `json:"subject"`
		Name         string                `json:"name"`
		AllowedRepos []string              `json:"allowed_repos"`
		Environments map[string]EnvBinding `json:"environments"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	id, tok, err := s.CreatePrincipal(r.Context(), req.Subject, req.Name, req.AllowedRepos, req.Environments)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_mcp_principal.create", map[string]any{"principal_id": id, "subject": req.Subject})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "subject": req.Subject, "token": tok})
}

func (s *Service) handleAdminRevokePrincipal(w http.ResponseWriter, r *http.Request) {
	subj := r.PathValue("subject")
	if err := s.RevokePrincipal(r.Context(), subj); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_mcp_principal.revoke", map[string]any{"subject": subj})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": subj})
}

func (s *Service) handleAdminEnqueueTask(w http.ResponseWriter, r *http.Request) {
	var in EnqueueInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	id, err := s.EnqueueTask(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_cloud_task.enqueue", map[string]any{"task_id": id, "repo": in.RepoName, "mode": in.Mode})
	writeJSON(w, http.StatusCreated, map[string]any{"task_id": id})
}

func (s *Service) handleAdminCancelTask(w http.ResponseWriter, r *http.Request) {
	var taskID int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &taskID); err != nil || taskID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid task id"})
		return
	}
	if err := s.CancelTask(r.Context(), taskID, "admin_cancelled"); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_cloud_task.cancel", map[string]any{"task_id": taskID})
	writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "state": TaskCancelled})
}

func (s *Service) handleAdminRerunTask(w http.ResponseWriter, r *http.Request) {
	var taskID int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &taskID); err != nil || taskID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid task id"})
		return
	}
	var (
		in        EnqueueInput
		state     string
		reqPolicy []byte
		prior     []byte
	)
	err := s.db.QueryRow(r.Context(), `SELECT repo_id, repo_name, mode, pr_number, head_ref, head_sha, base_ref, base_sha,
			trigger_mode, fast_checks, debounce_seconds, max_concurrency, bind_timeout_seconds, timeout_seconds,
			result_grace_seconds, lost_retries, priority, requested_policy, rules_commit, instructions,
			allowed_repos, prior_findings, state
		FROM ai_cloud_tasks WHERE id=$1`, taskID).
		Scan(&in.RepoID, &in.RepoName, &in.Mode, &in.PRNumber, &in.HeadRef, &in.HeadSHA, &in.BaseRef, &in.BaseSHA,
			&in.TriggerMode, &in.FastChecks, &in.DebounceSeconds, &in.MaxConcurrency, &in.BindTimeoutSeconds, &in.TimeoutSeconds,
			&in.ResultGraceSeconds, &in.LostRetries, &in.Priority, &reqPolicy, &in.RulesCommit, &in.Instructions,
			&in.AllowedRepos, &prior, &state)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if state == TaskDebouncing || state == TaskWaitingCI || state == TaskReady || state == TaskRunning {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "cannot rerun non-terminal task"})
		return
	}
	var ov PolicyOverride
	if json.Unmarshal(reqPolicy, &ov) == nil {
		in.PolicyOverride = &ov
	}
	_ = json.Unmarshal(prior, &in.PriorFindings)
	in.TriggerSource = "admin_rerun"
	in.RerunOf = taskID
	newID, err := s.EnqueueTask(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	_ = store.Audit(r.Context(), s.db, "admin", "ai_cloud_task.rerun", map[string]any{"task_id": newID, "rerun_of": taskID})
	writeJSON(w, http.StatusCreated, map[string]any{"task_id": newID, "rerun_of": taskID})
}

func (s *Service) handleAdminGetTask(w http.ResponseWriter, r *http.Request) {
	var taskID int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &taskID); err != nil || taskID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid task id"})
		return
	}
	var (
		repoName, mode, state, reason, skipReason string
		headSHA, baseSHA                          string
		readyAt, startedAt, finishedAt            *time.Time
		createdAt                                 time.Time
		epoch                                     int64
		lostCount                                 int
		polRaw, ciRaw                             []byte
	)
	err := s.db.QueryRow(r.Context(), `SELECT repo_name, mode, state, state_reason, last_skip_reason,
			head_sha, base_sha, epoch, lost_count, requested_policy, ci_snapshot,
			created_at, ready_at, started_at, finished_at
		FROM ai_cloud_tasks WHERE id=$1`, taskID).
		Scan(&repoName, &mode, &state, &reason, &skipReason,
			&headSHA, &baseSHA, &epoch, &lostCount, &polRaw, &ciRaw,
			&createdAt, &readyAt, &startedAt, &finishedAt)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	rows, err := s.db.Query(r.Context(), `SELECT id, epoch, phase, coalesce(session_id, ''), verdict, failure_code,
			failure_message, quota_leak_warned, archive_state, archive_attempts, archive_error,
			policy_snapshot, created_at, bound_at, finished_at
		FROM ai_cloud_attempts WHERE task_id=$1 ORDER BY epoch`, taskID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	attempts := []map[string]any{}
	for rows.Next() {
		var (
			aid, aepoch                              int64
			phase, sid, verdict, fcode, fmsg, astate string
			aerr                                     string
			leak                                     bool
			atries                                   int
			asnap                                    []byte
			acreated                                 time.Time
			abound, afinished                        *time.Time
		)
		if err := rows.Scan(&aid, &aepoch, &phase, &sid, &verdict, &fcode, &fmsg, &leak, &astate, &atries, &aerr, &asnap, &acreated, &abound, &afinished); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		item := map[string]any{
			"attempt_id":        aid,
			"epoch":             aepoch,
			"phase":             phase,
			"session_id":        sid,
			"verdict":           verdict,
			"failure_code":      fcode,
			"failure_message":   fmsg,
			"quota_leak_warned": leak,
			"archive_state":     astate,
			"archive_attempts":  atries,
			"archive_error":     aerr,
			"policy_snapshot":   json.RawMessage(asnap),
			"created_at":        acreated.UTC().Format(time.RFC3339),
		}
		if abound != nil {
			item["bound_at"] = abound.UTC().Format(time.RFC3339)
			item["bind_latency_ms"] = abound.Sub(acreated).Milliseconds()
		}
		if afinished != nil {
			item["finished_at"] = afinished.UTC().Format(time.RFC3339)
			item["total_latency_ms"] = afinished.Sub(acreated).Milliseconds()
			if abound != nil {
				item["execution_ms"] = afinished.Sub(*abound).Milliseconds()
			}
		}
		attempts = append(attempts, item)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	metrics := map[string]any{}
	if readyAt != nil {
		metrics["debounce_wait_ms"] = readyAt.Sub(createdAt).Milliseconds()
	}
	if readyAt != nil && startedAt != nil {
		outQueue := startedAt.Sub(*readyAt).Milliseconds()
		metrics["wakeup_to_acquire_ms"] = outQueue
	}
	if finishedAt != nil {
		metrics["end_to_end_ms"] = finishedAt.Sub(createdAt).Milliseconds()
	}
	if n := len(attempts); n > 0 {
		if v, ok := attempts[n-1]["bind_latency_ms"]; ok {
			metrics["bind_latency_ms"] = v
		}
		if v, ok := attempts[n-1]["execution_ms"]; ok {
			metrics["execution_ms"] = v
		}
	}
	out := map[string]any{
		"task_id":          taskID,
		"repo_name":        repoName,
		"mode":             mode,
		"state":            state,
		"state_reason":     reason,
		"last_skip_reason": skipReason,
		"head_sha":         headSHA,
		"base_sha":         baseSHA,
		"epoch":            epoch,
		"lost_count":       lostCount,
		"requested_policy": json.RawMessage(polRaw),
		"ci_snapshot":      json.RawMessage(ciRaw),
		"attempts":         attempts,
		"metrics":          metrics,
	}
	if readyAt != nil && startedAt != nil {
		out["queue_wait_ms"] = startedAt.Sub(*readyAt).Milliseconds()
	}
	if state == TaskReady && skipReason == "missing_environment_binding" {
		out["diagnostic"] = fmt.Sprintf("任务已就绪，但最近尝试领取的 MCP 主体尚未为仓库 %s（或默认 *）绑定 Codex Cloud environment_id", repoName)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) handleAdminSweep(w http.ResponseWriter, r *http.Request) {
	if err := s.SweepOnce(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
