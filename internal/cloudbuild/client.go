// Package cloudbuild 是 Google Cloud Build REST v1 的最小客户端：创建、按 ID 取、按 tag 列、取消 build（都用
// projects/{project}/locations/{region} 下的区域路径），以及用服务账号密钥（JWT bearer，RS256）换 access token。
//
// 创建没有幂等键，不重试；其他请求对网络错误、401（换新 token）、429、5xx 做有限重试。错误信息中不含 access token。
package cloudbuild

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/endpoint"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

const (
	// DefaultAPIBase 是 Cloud Build API 的服务端点。
	DefaultAPIBase = "https://cloudbuild.googleapis.com"
	// DefaultTokenURL 是 Google 的 OAuth 2.0 token 端点，也是 JWT 的 aud。
	DefaultTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // 公开的端点地址，不是凭据
	// Scope 是 Cloud Build API 要求的 OAuth scope。
	Scope = "https://www.googleapis.com/auth/cloud-platform"
)

const (
	requestTimeout  = 30 * time.Second
	defaultAttempts = 3
	maxBody         = 8 << 20
	maxErrorBody    = 8 << 10
	maxMessage      = 500
)

// Options 是 Client 的可选参数，零值即生产配置。
type Options struct {
	// APIBase、TokenURL 为空时用 DefaultAPIBase、DefaultTokenURL；必须是 https（本机地址可以用 http）。
	APIBase  string
	TokenURL string
	// HTTPClient 只取它的 Transport；超时和重定向策略由 Client 决定。
	HTTPClient *http.Client
	Now        func() time.Time
	// Attempts、Backoff 是可重试请求的最多尝试次数和第一次重试前的等待，零值用默认值。
	Attempts int
	Backoff  time.Duration
}

// Client 以一个服务账号的身份调用 Cloud Build API，可以并发使用。
type Client struct {
	key      *Key
	apiBase  string
	tokenURL string
	hc       *http.Client
	now      func() time.Time
	attempts int
	backoff  time.Duration

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// New 返回用 key 认证的客户端。
func New(key *Key, opts Options) (*Client, error) {
	if key == nil || key.Private == nil || key.Email == "" {
		return nil, errors.New("缺少服务账号密钥")
	}
	c := &Client{
		key:      key,
		apiBase:  cmp.Or(opts.APIBase, DefaultAPIBase),
		tokenURL: cmp.Or(opts.TokenURL, DefaultTokenURL),
		hc: &http.Client{
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:      opts.Now,
		attempts: defaultAttempts,
		backoff:  httpretry.DefaultBackoff,
	}
	if err := endpoint.Check(c.apiBase, "Cloud Build API 地址"); err != nil {
		return nil, err
	}
	if err := endpoint.Check(c.tokenURL, "OAuth token 端点"); err != nil {
		return nil, err
	}
	c.apiBase = strings.TrimRight(c.apiBase, "/")
	if opts.HTTPClient != nil && opts.HTTPClient.Transport != nil {
		c.hc.Transport = opts.HTTPClient.Transport
	}
	if c.now == nil {
		c.now = time.Now
	}
	if opts.Attempts > 0 {
		c.attempts = opts.Attempts
	}
	if opts.Backoff > 0 {
		c.backoff = opts.Backoff
	}
	return c, nil
}

// APIError 是 Cloud Build 返回的非 2xx 响应。Code 是 google.rpc 的状态名（如 PERMISSION_DENIED），Message 是平台的说明。
type APIError struct {
	Method, Path string
	Status       int
	Code         string
	Message      string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("Cloud Build %s %s：HTTP %d", e.Method, e.Path, e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += "：" + e.Message
	}
	return s
}

// IsStatus 判断 err 是否是 HTTP 状态码为 status 的 *APIError。
func IsStatus(err error, status int) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && e.Status == status
}

// NotSentError 表示请求没有发给 Cloud Build（拿不到 access token、请求无法构造）：这次操作在平台上一定没有生效。
type NotSentError struct{ Err error }

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

type call struct {
	method string
	path   string
	query  url.Values
	body   any
	retry  bool
}

func (c *Client) do(ctx context.Context, r call, out any) error {
	var body []byte
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return &NotSentError{fmt.Errorf("调用 Cloud Build %s %s：编码请求：%w", r.method, r.path, err)}
		}
		body = b
	}
	target := c.apiBase + r.path
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	var used []string
	scrub := func(s string) string { return redact.String(s, used...) }
	send := func() (*http.Response, error) {
		token, err := c.accessToken(ctx)
		if err != nil {
			return nil, &NotSentError{fmt.Errorf("调用 Cloud Build %s %s：%w", r.method, r.path, err)}
		}
		used = append(used, token)
		req, err := http.NewRequestWithContext(ctx, r.method, target, bytes.NewReader(body))
		if err != nil {
			return nil, &NotSentError{fmt.Errorf("调用 Cloud Build %s %s：构造请求：%w", r.method, r.path, err)}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.hc.Do(req)
		if err == nil && resp.StatusCode == http.StatusUnauthorized {
			c.dropToken(token)
		}
		return resp, err
	}
	retryable := func(status int) bool { return httpretry.Retryable(status) || status == http.StatusUnauthorized }
	resp, err := c.roundTrip(ctx, r.retry, retryable, send)
	if err != nil {
		if _, ok := errors.AsType[*NotSentError](err); ok {
			return err
		}
		return fmt.Errorf("调用 Cloud Build %s %s：没有收到响应：%w", r.method, r.path, httpretry.Transport(err, scrub))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(r, resp, used)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("调用 Cloud Build %s %s：读取响应：%w", r.method, r.path, httpretry.Transport(err, scrub))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("调用 Cloud Build %s %s：响应无法解析", r.method, r.path)
	}
	return nil
}

func (c *Client) roundTrip(ctx context.Context, retry bool, retryable func(int) bool, send func() (*http.Response, error)) (*http.Response, error) {
	wait := c.backoff
	for attempt := 1; ; attempt++ {
		resp, err := send()
		delay := wait
		switch {
		case err != nil:
			if _, ok := errors.AsType[*NotSentError](err); ok || !retry || ctx.Err() != nil || attempt >= c.attempts {
				return nil, err
			}
		case retry && attempt < c.attempts && retryable(resp.StatusCode):
			if d, ok := httpretry.RetryAfter(resp.Header.Get("Retry-After")); ok {
				delay = d
			}
			drain(resp)
		default:
			return resp, nil
		}
		if err := httpretry.Sleep(ctx, delay); err != nil {
			return nil, err
		}
		wait = min(wait*2, httpretry.MaxBackoff)
	}
}

func apiError(r call, resp *http.Response, secrets []string) error {
	e := &APIError{Method: r.method, Path: r.path, Status: resp.StatusCode}
	raw := redact.ReadLimited(resp.Body, maxErrorBody, secrets...)
	var body struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &body) == nil {
		e.Code = body.Error.Status
		e.Message = shorten.Text(body.Error.Message, maxMessage)
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

func drain(resp *http.Response) {
	httpretry.Discard(resp.Body)
	_ = resp.Body.Close()
}
