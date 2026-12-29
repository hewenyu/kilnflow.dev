package gcp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/endpoint"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
)

//nolint:gosec // G101 误报：标准 OAuth2/STS/IAM 协议常量，不是凭据
const (
	computeScope               = "https://www.googleapis.com/auth/compute"
	cloudPlatformScope         = "https://www.googleapis.com/auth/cloud-platform"
	cloudPlatformReadOnlyScope = "https://www.googleapis.com/auth/cloud-platform.read-only"
	defaultOAuthURL            = "https://oauth2.googleapis.com/token"
	defaultSTSURL              = "https://sts.googleapis.com/v1/token"
	defaultIAMCredentialsURL   = "https://iamcredentials.googleapis.com"
	jwtGrantType               = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	stsGrantType               = "urn:ietf:params:oauth:grant-type:token-exchange"
	stsRequestedTokenType      = "urn:ietf:params:oauth:token-type:access_token"
	stsSubjectTokenType        = "urn:ietf:params:oauth:token-type:jwt"
	wifOIDCTokenTTL            = 5 * time.Minute
	wifAccessTokenLifetime     = "3600s"
	tokenRefreshMargin         = 5 * time.Minute
	maxErrorBodyBytes          = 64 << 10
	keyHintPrefixLen           = 8
)

// OIDCSigner 签发用于 GCP Workload Identity Federation 令牌交换的短命 OIDC JWT。
type OIDCSigner interface {
	SignToken(ctx context.Context, audience, subject string, ttl time.Duration) (string, error)
}

// OIDCSignerFunc 将函数适配为 OIDCSigner。
type OIDCSignerFunc func(ctx context.Context, audience, subject string, ttl time.Duration) (string, error)

// SignToken 调用底层函数签发短命 OIDC JWT。
func (f OIDCSignerFunc) SignToken(ctx context.Context, audience, subject string, ttl time.Duration) (string, error) {
	return f(ctx, audience, subject, ttl)
}

type accessTokenSource interface {
	Token(ctx context.Context) (string, error)
	AuthMode() string
	Identity() string
}

type serviceAccountKeyJSON struct {
	Type         string `json:"type"`
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	TokenURI     string `json:"token_uri"`
}

type serviceAccount struct {
	ProjectID    string
	PrivateKeyID string
	PrivateKey   *rsa.PrivateKey
	ClientEmail  string
	TokenURI     string
}

func parseServiceAccount(credsJSON []byte) (*serviceAccount, error) {
	if len(credsJSON) == 0 {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "缺少 GCP 服务账号凭据 JSON"}
	}
	var raw serviceAccountKeyJSON
	if err := json.Unmarshal(credsJSON, &raw); err != nil {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "解析 GCP 服务账号凭据 JSON 失败：" + redactSecrets(err.Error(), string(credsJSON)),
		}
	}
	if raw.Type != "" && raw.Type != "service_account" {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("不支持的 GCP 凭据类型 %q，需要 service_account", redactSecrets(raw.Type, raw.PrivateKey, raw.PrivateKeyID)),
		}
	}
	email := strings.TrimSpace(raw.ClientEmail)
	if email == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 凭据缺少 client_email"}
	}
	if strings.TrimSpace(raw.PrivateKey) == "" {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 凭据缺少 private_key"}
	}
	key, err := parseRSAPrivateKey([]byte(raw.PrivateKey))
	if err != nil {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "解析 GCP 私钥失败：" + redactSecrets(err.Error(), raw.PrivateKey, raw.PrivateKeyID),
		}
	}
	tokenURI := strings.TrimSpace(raw.TokenURI)
	if tokenURI != "" {
		if err := endpoint.Check(tokenURI, "GCP 服务账号 token_uri"); err != nil {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: redactSecrets(err.Error(), raw.PrivateKey, raw.PrivateKeyID),
			}
		}
	}
	return &serviceAccount{
		ProjectID:    strings.TrimSpace(raw.ProjectID),
		PrivateKeyID: strings.TrimSpace(raw.PrivateKeyID),
		PrivateKey:   key,
		ClientEmail:  email,
		TokenURI:     tokenURI,
	}, nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("未找到有效的 PEM 块")
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("私钥不是 RSA 类型")
		}
		return rsaKey, nil
	}
	rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("无法按 PKCS#8 或 PKCS#1 解析 RSA 私钥：%w", err)
	}
	return rsaKey, nil
}

// CredentialsHint 校验 GCP 服务账号 JSON 并返回脱敏标识，便于在 GCP 控制台定位对应密钥。
func CredentialsHint(credsJSON []byte) (string, error) {
	sa, err := parseServiceAccount(credsJSON)
	if err != nil {
		return "", err
	}
	if sa.PrivateKeyID == "" {
		return sa.ClientEmail, nil
	}
	shortID := sa.PrivateKeyID
	if len(shortID) > keyHintPrefixLen {
		shortID = shortID[:keyHintPrefixLen]
	}
	return fmt.Sprintf("%s (key:%s)", sa.ClientEmail, shortID), nil
}

// ProviderCredentialsHint 按认证模式校验凭据并返回脱敏标识。
func ProviderCredentialsHint(cfg ProviderConfig, credsJSON []byte) (string, error) {
	if cfg.EffectiveAuthMode() == AuthModeWIFOIDC {
		if len(bytes.TrimSpace(credsJSON)) > 0 {
			return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP WIF 无密钥模式不接受服务账号私钥 JSON"}
		}
		return fmt.Sprintf("wif:%s (sub:%s)", cfg.ImpersonateServiceAccount, cfg.WIFSubject), nil
	}
	return CredentialsHint(credsJSON)
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid,omitempty"`
}

type jwtClaims struct {
	Iss   string `json:"iss"`
	Scope string `json:"scope"`
	Aud   string `json:"aud"`
	Exp   int64  `json:"exp"`
	Iat   int64  `json:"iat"`
}

func signServiceAccountJWT(sa *serviceAccount, audience string, now time.Time) (string, error) {
	hdrBytes, err := json.Marshal(jwtHeader{
		Alg: "RS256",
		Typ: "JWT",
		Kid: sa.PrivateKeyID,
	})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(jwtClaims{
		Iss:   sa.ClientEmail,
		Scope: computeScope + " " + cloudPlatformReadOnlyScope,
		Aud:   audience,
		Iat:   now.Unix(),
		Exp:   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, sa.PrivateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

type tokenSource struct {
	sa         *serviceAccount
	oauthURL   string
	httpClient *http.Client
	now        func() time.Time

	mu     sync.Mutex
	token  string
	expiry time.Time
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (s *tokenSource) AuthMode() string { return AuthModeServiceAccountKey }

func (s *tokenSource) Identity() string { return s.sa.ClientEmail }

func (s *tokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Add(tokenRefreshMargin).Before(s.expiry) {
		return s.token, nil
	}

	assertion, err := signServiceAccountJWT(s.sa, s.oauthURL, now)
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrAuth, Message: "签发 GCP JWT 断言失败", Err: err}
	}

	form := url.Values{
		"grant_type": {jwtGrantType},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.oauthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "构造 GCP OAuth 请求失败", Err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrTransient, Message: "请求 GCP OAuth 令牌失败", Err: err}
	}
	defer func() {
		httpretry.Discard(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrTransient, Message: "读取 GCP OAuth 响应失败", Err: err}
	}

	var parsed oauthTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(parsed.ErrorDescription)
		if detail == "" {
			detail = strings.TrimSpace(parsed.Error)
		}
		if detail == "" {
			detail = strings.TrimSpace(string(body))
		}
		detail = redactSecrets(detail, assertion, parsed.AccessToken, s.sa.PrivateKeyID)
		kind := cloud.ErrAuth
		if httpretry.Retryable(resp.StatusCode) {
			kind = cloud.ErrTransient
		}
		return "", &cloud.CloudError{
			Kind:    kind,
			Message: fmt.Sprintf("换取 GCP OAuth 令牌失败（HTTP %d）：%s", resp.StatusCode, detail),
		}
	}
	if parsed.AccessToken == "" {
		return "", &cloud.CloudError{Kind: cloud.ErrAuth, Message: "GCP OAuth 响应缺少 access_token"}
	}

	s.token = parsed.AccessToken
	if parsed.ExpiresIn > 0 {
		s.expiry = now.Add(time.Duration(parsed.ExpiresIn) * time.Second)
	} else {
		s.expiry = now
	}
	return s.token, nil
}

type wifTokenSource struct {
	signer            OIDCSigner
	audience          string
	subject           string
	impersonateSA     string
	stsURL            string
	iamCredentialsURL string
	httpClient        *http.Client
	now               func() time.Time

	mu     sync.Mutex
	token  string
	expiry time.Time
}

type stsExchangeRequest struct {
	GrantType          string `json:"grantType"`
	Audience           string `json:"audience"`
	Scope              string `json:"scope"`
	RequestedTokenType string `json:"requestedTokenType"`
	SubjectToken       string `json:"subjectToken"`
	SubjectTokenType   string `json:"subjectTokenType"`
}

type generateAccessTokenRequest struct {
	Scope    []string `json:"scope"`
	Lifetime string   `json:"lifetime"`
}

type generateAccessTokenResponse struct {
	AccessToken string `json:"accessToken"`
	ExpireTime  string `json:"expireTime"`
}

func (s *wifTokenSource) AuthMode() string { return AuthModeWIFOIDC }

func (s *wifTokenSource) Identity() string {
	return fmt.Sprintf("%s (sub:%s)", s.impersonateSA, s.subject)
}

func (s *wifTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Add(tokenRefreshMargin).Before(s.expiry) {
		return s.token, nil
	}

	oidcJWT, err := s.signer.SignToken(ctx, s.audience, s.subject, wifOIDCTokenTTL)
	if err != nil {
		if ce, ok := errors.AsType[*cloud.CloudError](err); ok {
			return "", ce
		}
		return "", &cloud.CloudError{Kind: cloud.ErrAuth, Message: "签发 GCP WIF OIDC 令牌失败", Err: err}
	}
	if strings.TrimSpace(oidcJWT) == "" {
		return "", &cloud.CloudError{Kind: cloud.ErrAuth, Message: "OIDC 签发器返回了空令牌"}
	}

	federatedToken, err := s.exchangeSTSToken(ctx, oidcJWT)
	if err != nil {
		return "", err
	}

	accessToken, expiry, err := s.generateImpersonatedToken(ctx, federatedToken, oidcJWT, now)
	if err != nil {
		return "", err
	}

	s.token = accessToken
	s.expiry = expiry
	return s.token, nil
}

func (s *wifTokenSource) exchangeSTSToken(ctx context.Context, oidcJWT string) (string, error) {
	payload, err := json.Marshal(stsExchangeRequest{
		GrantType:          stsGrantType,
		Audience:           s.audience,
		Scope:              cloudPlatformScope,
		RequestedTokenType: stsRequestedTokenType,
		SubjectToken:       oidcJWT,
		SubjectTokenType:   stsSubjectTokenType,
	})
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "序列化 GCP STS 请求失败", Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.stsURL, bytes.NewReader(payload))
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "构造 GCP STS 请求失败", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrTransient, Message: "请求 GCP STS 令牌交换失败", Err: err}
	}
	defer func() {
		httpretry.Discard(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return "", &cloud.CloudError{Kind: cloud.ErrTransient, Message: "读取 GCP STS 响应失败", Err: err}
	}

	var parsed oauthTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(parsed.ErrorDescription)
		if detail == "" {
			detail = strings.TrimSpace(parsed.Error)
		}
		if detail == "" {
			detail = strings.TrimSpace(string(body))
		}
		detail = redactSecrets(detail, oidcJWT, parsed.AccessToken)
		kind := classifySTSError(resp.StatusCode, parsed.Error)
		return "", &cloud.CloudError{
			Kind:    kind,
			Message: fmt.Sprintf("GCP STS 联邦令牌交换失败（HTTP %d）：%s", resp.StatusCode, detail),
		}
	}
	if parsed.AccessToken == "" {
		return "", &cloud.CloudError{Kind: cloud.ErrAuth, Message: "GCP STS 响应缺少 access_token"}
	}
	return parsed.AccessToken, nil
}

func classifySTSError(status int, errCode string) cloud.ErrorKind {
	if httpretry.Retryable(status) {
		return cloud.ErrTransient
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return cloud.ErrAuth
	}
	switch strings.ToLower(strings.TrimSpace(errCode)) {
	case "invalid_grant", "unauthorized_client", "access_denied":
		return cloud.ErrAuth
	case "invalid_request", "invalid_target", "unsupported_grant_type":
		return cloud.ErrInvalidConfig
	}
	if status == http.StatusBadRequest {
		return cloud.ErrInvalidConfig
	}
	return cloud.ErrAuth
}

func (s *wifTokenSource) generateImpersonatedToken(ctx context.Context, federatedToken, oidcJWT string, now time.Time) (string, time.Time, error) {
	endpoint := fmt.Sprintf("%s/v1/projects/-/serviceAccounts/%s:generateAccessToken",
		s.iamCredentialsURL, url.PathEscape(s.impersonateSA))
	payload, err := json.Marshal(generateAccessTokenRequest{
		Scope:    []string{computeScope, cloudPlatformReadOnlyScope},
		Lifetime: wifAccessTokenLifetime,
	})
	if err != nil {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "序列化 GCP IAM Credentials 请求失败", Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "构造 GCP IAM Credentials 请求失败", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+federatedToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "请求 GCP IAM Credentials 生成访问令牌失败", Err: err}
	}
	defer func() {
		httpretry.Discard(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "读取 GCP IAM Credentials 响应失败", Err: err}
	}

	if resp.StatusCode != http.StatusOK {
		_, detail := parseComputeErrorBody(body)
		detail = redactSecrets(detail, oidcJWT, federatedToken)
		kind := classifyIAMCredentialsError(resp.StatusCode)
		return "", time.Time{}, &cloud.CloudError{
			Kind:    kind,
			Message: fmt.Sprintf("模拟 GCP 服务账号 %s 获取访问令牌失败（HTTP %d）：%s", s.impersonateSA, resp.StatusCode, detail),
		}
	}

	var parsed generateAccessTokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "解析 GCP IAM Credentials 响应失败", Err: err}
	}
	if parsed.AccessToken == "" {
		return "", time.Time{}, &cloud.CloudError{Kind: cloud.ErrAuth, Message: "GCP IAM Credentials 响应缺少 accessToken"}
	}
	expiry := now
	if parsed.ExpireTime != "" {
		if ts, err := time.Parse(time.RFC3339Nano, parsed.ExpireTime); err == nil {
			expiry = ts
		}
	}
	return parsed.AccessToken, expiry, nil
}

func classifyIAMCredentialsError(status int) cloud.ErrorKind {
	if httpretry.Retryable(status) {
		return cloud.ErrTransient
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return cloud.ErrAuth
	case http.StatusBadRequest, http.StatusNotFound:
		return cloud.ErrInvalidConfig
	default:
		return cloud.ErrTransient
	}
}

func redactSecrets(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
	}
	return msg
}
