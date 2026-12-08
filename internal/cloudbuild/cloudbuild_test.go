package cloudbuild_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/fakecloudbuild"
)

const region = "us-central1"

var loc = cloudbuild.Location{Project: fakecloudbuild.Project, Region: region}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClient(t *testing.T, f *fakecloudbuild.Server, now func() time.Time) *cloudbuild.Client {
	t.Helper()
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	c, err := cloudbuild.New(key, cloudbuild.Options{
		APIBase: f.URL, TokenURL: f.TokenURL, HTTPClient: f.Client(), Now: now, Backoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newFake(t *testing.T) *fakecloudbuild.Server {
	t.Helper()
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)
	return f
}

func TestParseKey(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	if key.Email != fakecloudbuild.Email || key.KeyID == "" || key.Private == nil {
		t.Fatalf("key = %+v", key)
	}
	const secretish = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	for name, in := range map[string]string{
		"不是 JSON":    "-----BEGIN PRIVATE KEY-----" + secretish,
		"type 不对":    `{"type":"authorized_user","client_email":"a@b","private_key":"x"}`,
		"缺 email":    `{"type":"service_account","private_key":"x"}`,
		"缺 key":      `{"type":"service_account","client_email":"a@b"}`,
		"key 不是 PEM": `{"type":"service_account","client_email":"a@b","private_key":"` + secretish + `"}`,
		"PEM 内容无法解析": `{"type":"service_account","client_email":"a@b","private_key":"-----BEGIN PRIVATE KEY-----\n` + secretish + `\n-----END PRIVATE KEY-----\n"}`,
	} {
		_, err := cloudbuild.ParseKey([]byte(in))
		if err == nil {
			t.Errorf("%s：应当报错", name)
			continue
		}
		if strings.Contains(err.Error(), secretish) {
			t.Errorf("%s：错误回显了密钥内容：%v", name, err)
		}
	}
}

func TestAccessTokenCachedUntilNearExpiry(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := newClient(t, f, clk.Now)
	id := f.Insert(region, "kiln-a1-e1")
	get := func() {
		t.Helper()
		if _, err := c.Get(t.Context(), loc, id); err != nil {
			t.Fatal(err)
		}
	}
	get()
	get()
	clk.Advance(50 * time.Minute)
	get()
	if n := f.TokenRequests(); n != 1 {
		t.Fatalf("有效期内应复用 access token：换了 %d 次", n)
	}
	clk.Advance(6 * time.Minute)
	get()
	if n := f.TokenRequests(); n != 2 {
		t.Fatalf("快过期时应换新：换了 %d 次", n)
	}
	get()
	if n := f.TokenRequests(); n != 2 {
		t.Fatalf("换新后应复用：换了 %d 次", n)
	}
}

func TestRejectedTokenIsReplaced(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	c := newClient(t, f, nil)
	id := f.Insert(region, "kiln-a1-e1")
	if _, err := c.Get(t.Context(), loc, id); err != nil {
		t.Fatal(err)
	}
	f.RevokeTokens()
	if _, err := c.Get(t.Context(), loc, id); err != nil {
		t.Fatalf("401 后应换新 token 重试：%v", err)
	}
	if n := f.TokenRequests(); n != 2 {
		t.Fatalf("token 请求 %d 次，期望 2", n)
	}
}

func TestProductionEndpointsIgnoreKeyTokenURI(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.String())
		mu.Unlock()
		if r.URL.Path == "/token" {
			return jsonResponse(http.StatusOK, `{"access_token":"tok-abcdef","token_type":"Bearer","expires_in":3600}`), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"b1","status":"QUEUED"}`), nil
	})
	c, err := cloudbuild.New(key, cloudbuild.Options{HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(t.Context(), loc, "b1"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST " + cloudbuild.DefaultTokenURL,
		"GET " + cloudbuild.DefaultAPIBase + "/v1/projects/" + fakecloudbuild.Project + "/locations/" + region + "/builds/b1",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("请求 = %q，期望 %q", seen, want)
	}
}

func TestNewRejectsInsecureEndpoints(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []cloudbuild.Options{
		{APIBase: "http://cloudbuild.example.com"},
		{TokenURL: "http://oauth.example.com/token"},
	} {
		if _, err := cloudbuild.New(key, o); err == nil {
			t.Errorf("New(%+v) 应当拒绝非 https 的地址", o)
		}
	}
}

func TestCreateIsNotRetried(t *testing.T) {
	t.Parallel()
	for name, inject := range map[string]func(*fakecloudbuild.Server){
		"5xx":    func(f *fakecloudbuild.Server) { f.FailNext(http.MethodPost, http.StatusServiceUnavailable, 1) },
		"已创建后断开": func(f *fakecloudbuild.Server) { f.DropNextCreate() },
		"已创建后 5xx": func(f *fakecloudbuild.Server) {
			f.FailNextCreateAfterApply(http.StatusInternalServerError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			c := newClient(t, f, nil)
			inject(f)
			_, err := c.Create(t.Context(), loc, &cloudbuild.Build{Steps: []cloudbuild.Step{{Name: "img"}}})
			if err == nil {
				t.Fatal("应当报错")
			}
			if n := f.Count(http.MethodPost, "/builds"); n != 1 {
				t.Fatalf("创建请求 %d 次，期望 1（不重试）", n)
			}
		})
	}
}

func TestReadsRetryTransientErrors(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	c := newClient(t, f, nil)
	id := f.Insert(region, "kiln-a1-e1")
	f.FailNext(http.MethodGet, http.StatusServiceUnavailable, 2)
	b, err := c.Get(t.Context(), loc, id)
	if err != nil {
		t.Fatalf("暂时性错误应重试：%v", err)
	}
	if b.ID != id || b.Status != cloudbuild.StatusQueued {
		t.Fatalf("build = %+v", b)
	}
	f.FailNext(http.MethodGet, http.StatusServiceUnavailable, 3)
	_, err = c.Get(t.Context(), loc, id)
	if !cloudbuild.IsStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("超过尝试次数后应返回 503：%v", err)
	}
	f.FailNext(http.MethodPost, http.StatusBadGateway, 1)
	if err := c.Cancel(t.Context(), loc, id); err != nil {
		t.Fatalf("取消应重试暂时性错误：%v", err)
	}
}

func TestGetNotFound(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	c := newClient(t, f, nil)
	_, err := c.Get(t.Context(), loc, "0000")
	if !cloudbuild.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("err = %v，期望 404", err)
	}
	if ae, ok := errors.AsType[*cloudbuild.APIError](err); !ok || ae.Code != "NOT_FOUND" {
		t.Fatalf("err = %#v，期望 Code NOT_FOUND", err)
	}
}

func TestListByTagFollowsPages(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	c := newClient(t, f, nil)
	const n = 120
	for range n {
		f.Insert(region, "kiln-a7-e1")
	}
	f.Insert(region, "kiln-a8-e1")
	f.Insert("europe-west1", "kiln-a7-e1")
	got, err := c.ListByTag(t.Context(), loc, "kiln-a7-e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("列出 %d 个，期望 %d", len(got), n)
	}
	if _, err := c.ListByTag(t.Context(), loc, `x" OR tags="y`); err == nil {
		t.Fatal("不合规则的 tag 应当报错，不能拼进 filter")
	}
}

func TestTokenEndpointFailureIsNotSent(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	c := newClient(t, f, nil)
	f.FailNextToken(http.StatusBadRequest, 1)
	_, err := c.Create(t.Context(), loc, &cloudbuild.Build{Steps: []cloudbuild.Step{{Name: "img"}}})
	if _, ok := errors.AsType[*cloudbuild.NotSentError](err); !ok {
		t.Fatalf("err = %v，期望 NotSentError", err)
	}
	if _, ok := errors.AsType[*cloudbuild.TokenError](err); !ok {
		t.Fatalf("err = %v，期望带 TokenError", err)
	}
	if n := f.Count(http.MethodPost, "/builds"); n != 0 {
		t.Fatalf("拿不到 token 时不应发出创建请求：%d 次", n)
	}
	f.FailNextToken(http.StatusServiceUnavailable, 1)
	if _, err := c.ListByTag(t.Context(), loc, "kiln-a1-e1"); err != nil {
		t.Fatalf("token 端点的暂时性错误应重试：%v", err)
	}
}

func TestErrorsDoNotContainAccessToken(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	key, err := cloudbuild.ParseKey(f.KeyJSON())
	if err != nil {
		t.Fatal(err)
	}
	const token = "ya29.secret-access-token"
	for name, api := range map[string]func(*http.Request) (*http.Response, error){
		"错误响应回显": func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad header `+r.Header.Get("Authorization")+`"}}`), nil
		},
		"401 回显": func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"`+r.Header.Get("Authorization")+`"}}`), nil
		},
		"传输错误回显": func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("proxy rejected " + r.Header.Get("Authorization"))
		},
	} {
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/token" {
				return jsonResponse(http.StatusOK, `{"access_token":"`+token+`","token_type":"Bearer","expires_in":3600}`), nil
			}
			return api(r)
		})
		c, err := cloudbuild.New(key, cloudbuild.Options{HTTPClient: &http.Client{Transport: rt}, Backoff: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		for op, run := range map[string]func() error{
			"Create": func() error { _, err := c.Create(t.Context(), loc, &cloudbuild.Build{}); return err },
			"Get":    func() error { _, err := c.Get(t.Context(), loc, "b1"); return err },
			"Cancel": func() error { return c.Cancel(t.Context(), loc, "b1") },
		} {
			err := run()
			if err == nil {
				t.Fatalf("%s/%s：应当报错", name, op)
			}
			if strings.Contains(err.Error(), token) {
				t.Fatalf("%s/%s：错误含 access token：%v", name, op, err)
			}
		}
	}
}

func TestDurationAndTag(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{
		time.Hour: "3600s", 90 * time.Minute: "5400s", 1500 * time.Millisecond: "2s",
	} {
		if got := cloudbuild.Duration(d); got != want {
			t.Errorf("Duration(%v) = %q，期望 %q", d, got, want)
		}
	}
	for tag, want := range map[string]bool{
		"kiln": true, "kiln-a1-e2": true, "_x.y-z": true, "-x": false, ".x": false, "": false,
		"a b": false, `a"`: false, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false,
	} {
		if got := cloudbuild.ValidTag(tag); got != want {
			t.Errorf("ValidTag(%q) = %v，期望 %v", tag, got, want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return f(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
