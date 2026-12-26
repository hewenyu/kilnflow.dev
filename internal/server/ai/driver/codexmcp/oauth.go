package codexmcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
)

var authorizePageTmpl = template.Must(template.New("authorize").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>授权 Kiln Cloud AI 审计</title>
<style>body{font-family:system-ui,sans-serif;max-width:460px;margin:72px auto;padding:24px;border:1px solid #d0d7de;border-radius:8px}h1{font-size:20px;margin:0 0 12px}p{color:#57606a;line-height:1.5}button{background:#1f883d;color:#fff;border:0;padding:8px 16px;border-radius:6px;cursor:pointer;font-size:14px}</style>
</head><body>
<h1>授权接入 Kiln AI 审计</h1>
<p>管理员：<strong>{{.Login}}</strong></p>
<p>客户端：<strong>{{.ClientName}}</strong>（<code>{{.ClientID}}</code>）</p>
<p>权限范围：<code>{{.Scope}}</code></p>
<form method="post" action="{{.Action}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="client_id" value="{{.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
<input type="hidden" name="state" value="{{.State}}">
<input type="hidden" name="resource" value="{{.Resource}}">
<input type="hidden" name="scope" value="{{.Scope}}">
<input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
<input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}">
<button type="submit" name="decision" value="approve">同意授权</button>
</form></body></html>`))

func (d *Driver) handleProtectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 d.resourceURL(),
		"authorization_servers":    []string{d.publicBase()},
		"scopes_supported":         []string{ScopeReview},
		"bearer_methods_supported": []string{"header"},
	})
}

func (d *Driver) handleAuthServerMetadata(w http.ResponseWriter, _ *http.Request) {
	base := d.publicBase()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic"},
		"scopes_supported":                      []string{ScopeReview},
	})
}

const (
	maxRedirectURIs    = 10
	maxOAuthFormBytes  = 64 << 10
	maxOAuthClients    = 64
	maxClientNameRunes = 256
	oauthRegisterLock  = int64(0x6b696c6e_6f617574)
	refreshGraceWindow = 2 * time.Minute
)

var errOAuthGrantInvalid = errors.New("授权凭据无效或已过期")

func (d *Driver) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthFormBytes)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "请求体无法解析")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRedirectURIs {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris 数量必须在 1 到 10 之间")
		return
	}
	for _, raw := range req.RedirectURIs {
		if !isValidRedirectURI(raw) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "不支持的 redirect_uri："+raw)
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if len([]rune(name)) > maxClientNameRunes {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name 过长")
		return
	}
	clientID := "kiln_" + randtoken.New(16)
	now := d.now()
	full := false
	err := d.db.Tx(r.Context(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock($1)`, oauthRegisterLock); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM ai_cloud_oauth_clients`).Scan(&count); err != nil {
			return err
		}
		if count >= maxOAuthClients {
			if _, err := tx.Exec(r.Context(), `DELETE FROM ai_cloud_oauth_clients c
				WHERE c.client_id IN (
					SELECT c2.client_id FROM ai_cloud_oauth_clients c2
					WHERE NOT EXISTS (
						SELECT 1 FROM ai_cloud_oauth_grants g
						WHERE g.client_id = c2.client_id AND g.revoked_at IS NULL
						  AND (g.refresh_expires_at > $1 OR g.access_expires_at > $1 OR g.code_expires_at > $1)
					)
					ORDER BY c2.created_at ASC, c2.client_id ASC
					LIMIT $2
				)`, now, count-maxOAuthClients+1); err != nil {
				return err
			}
			if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM ai_cloud_oauth_clients`).Scan(&count); err != nil {
				return err
			}
			if count >= maxOAuthClients {
				full = true
				return nil
			}
		}
		_, err := tx.Exec(r.Context(), `INSERT INTO ai_cloud_oauth_clients (client_id, client_name, redirect_uris, created_at) VALUES ($1,$2,$3,$4)`,
			clientID, name, req.RedirectURIs, now)
		return err
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "保存客户端失败")
		return
	}
	if full {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "已达到 OAuth 客户端数量上限")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  clientID,
		"client_name":                name,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func (d *Driver) handleOAuthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	login, csrf, ok, err := d.checkBrowserAdmin(w, r)
	if err != nil || !ok {
		return
	}
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")
	resource := q.Get("resource")
	if resource == "" {
		resource = d.resourceURL()
	}
	scope := q.Get("scope")
	if scope == "" {
		scope = ScopeReview
	} else if scope != ScopeReview {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "不支持的 scope")
		return
	}
	if q.Get("response_type") != "code" || method != "S256" || challenge == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "需要 response_type=code 与 S256 PKCE code_challenge")
		return
	}
	clientName, err := d.lookupClientRedirect(r, clientID, redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", err.Error())
		return
	}
	if resource != d.resourceURL() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource 不匹配")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = authorizePageTmpl.Execute(w, map[string]string{
		"Login":               login,
		"CSRF":                csrf,
		"Action":              r.URL.Path,
		"ClientID":            clientID,
		"ClientName":          clientName,
		"RedirectURI":         redirectURI,
		"State":               q.Get("state"),
		"Resource":            resource,
		"Scope":               scope,
		"CodeChallenge":       challenge,
		"CodeChallengeMethod": method,
	})
}

func (d *Driver) handleOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	_, csrf, ok, err := d.checkBrowserAdmin(w, r)
	if err != nil || !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "表单无法解析")
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(csrf)) != 1 {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "CSRF 校验失败")
		return
	}
	if r.FormValue("decision") == "deny" {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "用户拒绝授权")
		return
	}
	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	challenge := r.FormValue("code_challenge")
	method := r.FormValue("code_challenge_method")
	resource := r.FormValue("resource")
	if resource == "" {
		resource = d.resourceURL()
	}
	scope := r.FormValue("scope")
	if scope == "" {
		scope = ScopeReview
	} else if scope != ScopeReview {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "不支持的 scope")
		return
	}
	if method != "S256" || challenge == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "必须使用 S256 PKCE")
		return
	}
	if _, err := d.lookupClientRedirect(r, clientID, redirectURI); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", err.Error())
		return
	}
	if resource != d.resourceURL() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource 不匹配")
		return
	}
	rawCode := randtoken.New(32)
	now := d.now()
	if _, err := d.db.Exec(r.Context(), `INSERT INTO ai_cloud_oauth_grants (
		client_id, code_hash, redirect_uri, code_challenge, code_expires_at, resource, scope, created_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		clientID, sha256Sum(rawCode), redirectURI, challenge, now.Add(defaultCodeTTL), resource, scope, now); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "保存授权码失败")
		return
	}
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("code", rawCode)
	if st := r.FormValue("state"); st != "" {
		q.Set("state", st)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound) //nolint:gosec // redirectURI 已通过 lookupClientRedirect 精确匹配注册列表
}

func (d *Driver) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "表单无法解析")
		return
	}
	clientID := strings.TrimSpace(r.FormValue("client_id"))
	if clientID == "" {
		if basicID, _, hasBasic := r.BasicAuth(); hasBasic {
			clientID = strings.TrimSpace(basicID)
		}
	}
	resource := strings.TrimSpace(r.FormValue("resource"))
	if resource == "" {
		resource = d.resourceURL()
	}
	if resource != d.resourceURL() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource 不匹配")
		return
	}
	switch r.FormValue("grant_type") {
	case "authorization_code":
		d.exchangeCode(w, r, clientID, resource)
	case "refresh_token":
		d.exchangeRefresh(w, r, clientID, resource)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "不支持的 grant_type")
	}
}

func (d *Driver) exchangeCode(w http.ResponseWriter, r *http.Request, clientID, resource string) {
	code := r.FormValue("code")
	redirectURI := r.FormValue("redirect_uri")
	verifier := r.FormValue("code_verifier")
	if code == "" || verifier == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "缺少 code、client_id 或 code_verifier")
		return
	}
	now := d.now()
	accessToken := randtoken.New(32)
	refreshToken := randtoken.New(32)
	var scope string
	err := d.db.Tx(r.Context(), func(tx pgx.Tx) error {
		var (
			id            int64
			storedClient  string
			storedRedir   string
			storedChall   string
			storedRes     string
			codeExpiresAt time.Time
			codeUsedAt    *time.Time
		)
		if err := tx.QueryRow(r.Context(), `SELECT id, client_id, redirect_uri, code_challenge, resource, scope, code_expires_at, code_used_at
			FROM ai_cloud_oauth_grants WHERE code_hash=$1 FOR UPDATE`, sha256Sum(code)).
			Scan(&id, &storedClient, &storedRedir, &storedChall, &storedRes, &scope, &codeExpiresAt, &codeUsedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errOAuthGrantInvalid
			}
			return err
		}
		if codeUsedAt != nil || !codeExpiresAt.After(now) || storedClient != clientID || storedRes != resource {
			return errOAuthGrantInvalid
		}
		if redirectURI != "" && redirectURI != storedRedir {
			return errOAuthGrantInvalid
		}
		if !verifyPKCES256(verifier, storedChall) {
			return errOAuthGrantInvalid
		}
		_, err := tx.Exec(r.Context(), `UPDATE ai_cloud_oauth_grants
			SET code_used_at=$2, access_token_hash=$3, refresh_token_hash=$4,
			    access_expires_at=$5, refresh_expires_at=$6
			WHERE id=$1`,
			id, now, sha256Sum(accessToken), sha256Sum(refreshToken),
			now.Add(defaultAccessTTL), now.Add(defaultRefreshTTL))
		return err
	})
	if err != nil {
		if errors.Is(err, errOAuthGrantInvalid) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", errOAuthGrantInvalid.Error())
		} else {
			d.log.Warn("OAuth 兑换授权码失败", "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "处理授权码失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"token_type":    "Bearer",
		"expires_in":    int(defaultAccessTTL / time.Second),
		"scope":         scope,
	})
}

func (d *Driver) exchangeRefresh(w http.ResponseWriter, r *http.Request, clientID, resource string) {
	refresh := r.FormValue("refresh_token")
	if refresh == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "缺少 refresh_token")
		return
	}
	now := d.now()
	newAccess := randtoken.New(32)
	newRefresh := randtoken.New(32)
	var scope string
	err := d.db.Tx(r.Context(), func(tx pgx.Tx) error {
		var (
			id           int64
			storedClient string
			storedRes    string
			expiresAt    *time.Time
			revokedAt    *time.Time
		)
		if err := tx.QueryRow(r.Context(), `SELECT id, client_id, resource, scope, refresh_expires_at, revoked_at
			FROM ai_cloud_oauth_grants WHERE refresh_token_hash=$1 FOR UPDATE`, sha256Sum(refresh)).
			Scan(&id, &storedClient, &storedRes, &scope, &expiresAt, &revokedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errOAuthGrantInvalid
			}
			return err
		}
		if revokedAt != nil || expiresAt == nil || !expiresAt.After(now) || storedRes != resource {
			return errOAuthGrantInvalid
		}
		if clientID != "" && clientID != storedClient {
			return errOAuthGrantInvalid
		}
		_, err := tx.Exec(r.Context(), `UPDATE ai_cloud_oauth_grants
			SET prev_access_token_hash=access_token_hash,
			    prev_access_expires_at=$6,
			    access_token_hash=$2,
			    refresh_token_hash=$3,
			    access_expires_at=$4,
			    refresh_expires_at=$5
			WHERE id=$1`,
			id, sha256Sum(newAccess), sha256Sum(newRefresh),
			now.Add(defaultAccessTTL), now.Add(defaultRefreshTTL), now.Add(refreshGraceWindow))
		return err
	})
	if err != nil {
		if errors.Is(err, errOAuthGrantInvalid) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", errOAuthGrantInvalid.Error())
		} else {
			d.log.Warn("OAuth 刷新令牌失败", "err", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "刷新令牌失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  newAccess,
		"refresh_token": newRefresh,
		"token_type":    "Bearer",
		"expires_in":    int(defaultAccessTTL / time.Second),
		"scope":         scope,
	})
}

func (d *Driver) verifyAccessToken(ctx context.Context, raw string) error {
	now := d.now()
	var id int64
	return d.db.QueryRow(ctx, `SELECT id FROM ai_cloud_oauth_grants
		WHERE ((access_token_hash=$1 AND access_expires_at > $2)
		    OR (prev_access_token_hash=$1 AND prev_access_expires_at > $2))
		  AND revoked_at IS NULL AND resource=$3`,
		sha256Sum(raw), now, d.resourceURL()).Scan(&id)
}

func (d *Driver) checkBrowserAdmin(w http.ResponseWriter, r *http.Request) (string, string, bool, error) {
	if d.auth == nil {
		http.Error(w, "未启用管理员会话认证", http.StatusServiceUnavailable)
		return "", "", false, errors.New("no browser auth")
	}
	login, csrf, ok, err := d.auth.AdminBrowserSession(r)
	if err != nil {
		http.Error(w, "读取管理员会话失败", http.StatusInternalServerError)
		return "", "", false, err
	}
	if !ok {
		http.Redirect(w, r, d.auth.LoginRedirectURL(r.URL.RequestURI()), http.StatusFound) //nolint:gosec // LoginRedirectURL 经 safeNext 仅允许站内 /oauth 与 /mcp/oauth 路径
		return "", "", false, nil
	}
	return login, csrf, true, nil
}

func (d *Driver) lookupClientRedirect(r *http.Request, clientID, redirectURI string) (string, error) {
	if clientID == "" || redirectURI == "" {
		return "", errors.New("缺少 client_id 或 redirect_uri")
	}
	var (
		name string
		uris []string
	)
	if err := d.db.QueryRow(r.Context(), `SELECT client_name, redirect_uris FROM ai_cloud_oauth_clients WHERE client_id=$1`, clientID).
		Scan(&name, &uris); err != nil {
		return "", errors.New("未知客户端")
	}
	if !slices.Contains(uris, redirectURI) {
		return "", errors.New("redirect_uri 未登记")
	}
	if name == "" {
		name = clientID
	}
	return name, nil
}

func verifyPKCES256(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func isValidRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" && u.Hostname() != "" {
		return true
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return true
		}
		if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().IsLoopback() {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}
