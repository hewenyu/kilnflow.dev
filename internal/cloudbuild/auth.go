package cloudbuild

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
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

const (
	assertionLifetime  = 30 * time.Minute
	assertionClockSkew = 30 * time.Second
	tokenRefreshBefore = 5 * time.Minute
	jwtBearerGrant     = "urn:ietf:params:oauth:grant-type:jwt-bearer" //nolint:gosec // OAuth grant type 的名字，不是凭据
	serviceAccountType = "service_account"
)

// Key 是服务账号密钥（JSON key）中用到的部分。密钥文件里的 token_uri 不采用，token 端点由 Options 决定。
type Key struct {
	Email   string
	KeyID   string
	Private *rsa.PrivateKey
}

// ParseKey 解析服务账号的 JSON key。错误信息不回显密钥内容。
func ParseKey(data []byte) (*Key, error) {
	var f struct {
		Type         string `json:"type"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
	}
	if json.Unmarshal(data, &f) != nil {
		return nil, errors.New("服务账号密钥不是有效的 JSON")
	}
	switch {
	case f.Type != serviceAccountType:
		return nil, fmt.Errorf("服务账号密钥的 type 必须是 %q", serviceAccountType)
	case f.ClientEmail == "":
		return nil, errors.New("服务账号密钥缺少 client_email")
	case f.PrivateKey == "":
		return nil, errors.New("服务账号密钥缺少 private_key")
	}
	k, err := parsePrivateKey([]byte(f.PrivateKey))
	if err != nil {
		return nil, err
	}
	return &Key{Email: f.ClientEmail, KeyID: f.PrivateKeyID, Private: k}, nil
}

func parsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("服务账号密钥的 private_key 不是 PEM 格式")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("服务账号密钥的 private_key 不是 RSA 密钥")
		}
		return rk, nil
	}
	k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("服务账号密钥的 private_key 无法解析")
	}
	return k, nil
}

// TokenError 是 token 端点拒绝换发 access token（非 2xx）。
type TokenError struct {
	Status      int
	Code        string
	Description string
}

func (e *TokenError) Error() string {
	s := fmt.Sprintf("换取 access token：HTTP %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Description != "" {
		s += "：" + e.Description
	}
	return s
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	tok, exp := c.token, c.tokenExp
	c.mu.Unlock()
	if tok != "" && exp.Sub(c.now()) > tokenRefreshBefore {
		return tok, nil
	}
	tok, exp, err := c.fetchToken(ctx)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.token, c.tokenExp = tok, exp
	c.mu.Unlock()
	return tok, nil
}

func (c *Client) dropToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token, c.tokenExp = "", time.Time{}
	}
}

func (c *Client) fetchToken(ctx context.Context) (string, time.Time, error) {
	issued := c.now()
	assertion, err := c.assertion(issued)
	if err != nil {
		return "", time.Time{}, err
	}
	form := url.Values{"grant_type": {jwtBearerGrant}, "assertion": {assertion}}.Encode()
	send := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form))
		if err != nil {
			return nil, &NotSentError{errors.New("换取 access token：构造请求失败")}
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		return c.hc.Do(req)
	}
	resp, err := c.roundTrip(ctx, true, httpretry.Retryable, send)
	if err != nil {
		if _, ok := errors.AsType[*NotSentError](err); ok {
			return "", time.Time{}, err
		}
		return "", time.Time{}, fmt.Errorf("换取 access token：没有收到响应：%w", httpretry.Transport(err, nil))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, tokenError(resp.StatusCode, raw)
	}
	if readErr != nil {
		return "", time.Time{}, errors.New("换取 access token：读取响应失败")
	}
	var body struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return "", time.Time{}, errors.New("换取 access token：响应无法解析")
	}
	switch {
	case body.AccessToken == "":
		return "", time.Time{}, errors.New("换取 access token：响应中没有 access_token")
	case body.ExpiresIn <= 0:
		return "", time.Time{}, errors.New("换取 access token：响应中没有有效的 expires_in")
	case body.TokenType != "" && !strings.EqualFold(body.TokenType, "Bearer"):
		return "", time.Time{}, errors.New("换取 access token：token_type 不是 Bearer")
	}
	return body.AccessToken, issued.Add(time.Duration(body.ExpiresIn) * time.Second), nil
}

func tokenError(status int, raw []byte) error {
	e := &TokenError{Status: status}
	var body struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(raw, &body) == nil {
		e.Code = shorten.Text(body.Error, maxMessage)
		e.Description = shorten.Text(body.Description, maxMessage)
	}
	return e
}

func (c *Client) assertion(now time.Time) (string, error) {
	h := map[string]string{"alg": "RS256", "typ": "JWT"}
	if c.key.KeyID != "" {
		h["kid"] = c.key.KeyID
	}
	header, err := json.Marshal(h)
	if err != nil {
		return "", fmt.Errorf("编码 JWT：%w", err)
	}
	iat := now.Add(-assertionClockSkew)
	claims, err := json.Marshal(map[string]any{
		"iss":   c.key.Email,
		"scope": Scope,
		"aud":   c.tokenURL,
		"iat":   iat.Unix(),
		"exp":   iat.Add(assertionLifetime).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("编码 JWT：%w", err)
	}
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key.Private, crypto.SHA256, sum[:])
	if err != nil {
		return "", &NotSentError{fmt.Errorf("签名 JWT：%w", err)}
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
