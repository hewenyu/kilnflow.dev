package gcp

import (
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
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
)

const (
	computeScope       = "https://www.googleapis.com/auth/compute"
	defaultOAuthURL    = "https://oauth2.googleapis.com/token"
	jwtGrantType       = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	tokenRefreshMargin = 5 * time.Minute
	maxErrorBodyBytes  = 64 << 10
	keyHintPrefixLen   = 8
)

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
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "解析 GCP 服务账号凭据 JSON 失败", Err: err}
	}
	if raw.Type != "" && raw.Type != "service_account" {
		return nil, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("不支持的 GCP 凭据类型 %q，需要 service_account", raw.Type),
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
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "解析 GCP 私钥失败", Err: err}
	}
	return &serviceAccount{
		ProjectID:    strings.TrimSpace(raw.ProjectID),
		PrivateKeyID: strings.TrimSpace(raw.PrivateKeyID),
		PrivateKey:   key,
		ClientEmail:  email,
		TokenURI:     strings.TrimSpace(raw.TokenURI),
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
		Scope: computeScope,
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
