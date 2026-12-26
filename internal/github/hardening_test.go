package github

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 默认客户端的重定向策略：阻止 https 降级、跨 origin 去掉 Authorization、限制重定向次数。
func TestSafeRedirect(t *testing.T) {
	t.Parallel()
	newReq := func(s string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "token secret")
		return r
	}

	t.Run("https 降级到 http 被拒绝", func(t *testing.T) {
		t.Parallel()
		via := []*http.Request{newReq("https://api.github.com/x")}
		err := SafeRedirect(newReq("http://api.github.com/x"), via)
		if !errors.Is(err, errInsecureRedirect) {
			t.Fatalf("err = %v，期望 errInsecureRedirect", err)
		}
	})

	t.Run("跨 origin 去掉 Authorization", func(t *testing.T) {
		t.Parallel()
		via := []*http.Request{newReq("https://api.github.com/x")}
		req := newReq("https://evil.example/x")
		if err := SafeRedirect(req, via); err != nil {
			t.Fatal(err)
		}
		if h := req.Header.Get("Authorization"); h != "" {
			t.Fatalf("跨 origin 仍带凭据：%q", h)
		}
	})

	t.Run("同一 origin 保留 Authorization", func(t *testing.T) {
		t.Parallel()
		via := []*http.Request{newReq("https://api.github.com/x")}
		req := newReq("https://API.GITHUB.COM:443/y")
		if err := SafeRedirect(req, via); err != nil {
			t.Fatal(err)
		}
		if h := req.Header.Get("Authorization"); h != "token secret" {
			t.Fatalf("同一 origin 应保留凭据：%q", h)
		}
	})

	t.Run("不同端口是不同 origin", func(t *testing.T) {
		t.Parallel()
		via := []*http.Request{newReq("https://api.github.com/x")}
		req := newReq("https://api.github.com:8443/y")
		if err := SafeRedirect(req, via); err != nil {
			t.Fatal(err)
		}
		if h := req.Header.Get("Authorization"); h != "" {
			t.Fatalf("不同端口仍带凭据：%q", h)
		}
	})

	t.Run("重定向次数上限", func(t *testing.T) {
		t.Parallel()
		first := newReq("https://api.github.com/x")
		via := make([]*http.Request, maxHTTPRedirects)
		for i := range via {
			via[i] = first
		}
		if err := SafeRedirect(newReq("https://api.github.com/y"), via); err == nil {
			t.Fatal("超过上限应报错")
		}
	})

	t.Run("没有之前的请求", func(t *testing.T) {
		t.Parallel()
		if err := SafeRedirect(newReq("https://api.github.com/x"), nil); err != nil {
			t.Fatalf("第一次跳转不应报错：%v", err)
		}
	})

	t.Run("自定义 HTTP 客户端缺省补齐 SafeRedirect", func(t *testing.T) {
		t.Parallel()
		c := &Client{HTTP: &http.Client{}}
		hc := c.httpc()
		if hc.CheckRedirect == nil {
			t.Fatal("httpc() 应自动补齐 CheckRedirect")
		}
		if err := hc.CheckRedirect(newReq("http://api.github.com/x"), []*http.Request{newReq("https://api.github.com/x")}); !errors.Is(err, errInsecureRedirect) {
			t.Fatalf("err = %v，期望 errInsecureRedirect", err)
		}
	})
}

// sameOrigin 按协议、主机名和有效端口比较。
func TestSameOrigin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://a.example/x", "https://a.example/y", true},
		{"https://a.example/x", "https://a.example:443/y", true},
		{"http://a.example/x", "http://a.example:80/y", true},
		{"https://a.example/x", "http://a.example/y", false},
		{"https://a.example/x", "https://b.example/y", false},
		{"https://a.example/x", "https://a.example:8443/y", false},
	}
	for _, c := range cases {
		a, err := url.Parse(c.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := url.Parse(c.b)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameOrigin(a, b); got != c.want {
			t.Errorf("sameOrigin(%s, %s) = %v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}

// 默认客户端带总超时和重定向策略。
func TestDefaultHTTPClient(t *testing.T) {
	t.Parallel()
	if defaultHTTP.Timeout != defaultHTTPTimeout {
		t.Errorf("Timeout = %v，期望 %v", defaultHTTP.Timeout, defaultHTTPTimeout)
	}
	if defaultHTTP.CheckRedirect == nil {
		t.Error("应设置 CheckRedirect")
	}
	var zero Client
	if zero.httpc() != defaultHTTP {
		t.Error("没有配置 HTTP 时应使用 defaultHTTP")
	}
}

// 签名长度不对时直接拒绝，不进入 hex 解码。
func TestVerifySignatureLength(t *testing.T) {
	t.Parallel()
	secret, body := []byte("s"), []byte("{}")
	good := Sign(secret, body)
	if !VerifySignature(secret, body, good) {
		t.Fatal("正确的签名应通过")
	}
	sum := sha256.Sum256(body)
	tests := []string{
		"",           // 没有前缀
		"sha256=",    // 空签名
		"sha256=abc", // 太短
		"sha256=" + hex.EncodeToString(sum[:]) + "0", // 太长
		"sha1=" + hex.EncodeToString(sum[:]),         // 算法不对
	}
	for _, h := range tests {
		if VerifySignature(secret, body, h) {
			t.Errorf("签名 %q 不应通过", h)
		}
	}
	if VerifySignature(nil, body, good) {
		t.Error("secret 为空时不应通过")
	}
}

// 只把 http:// 和 https:// 开头的地址当作完整地址；其他既不是 API 路径（/ 开头）也不是 http(s) 地址的值
// 直接拒绝，不会拼接成畸形 URL 发给 API。
func TestDoOnlyAbsoluteHTTPURLs(t *testing.T) {
	t.Parallel()
	f, c, _ := newFakeAPI(t)
	err := c.App(t.Context(), http.MethodGet, "httpx://evil.example/x", nil, nil)
	if err == nil {
		t.Fatal("不是 http(s) 地址也不是 API 路径时应报错")
	}
	if !NotApplied(err) {
		t.Errorf("请求没有发出，应满足 NotApplied：%v", err)
	}
	if reqs := f.requests(); len(reqs) != 0 {
		t.Fatalf("不应发出请求：%v", reqs)
	}
	// / 开头的路径仍然拼接到 API 地址
	f.handle("GET /repos/o/r", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{})
	})
	if err := c.App(t.Context(), http.MethodGet, "/repos/o/r", nil, nil); err != nil {
		t.Fatalf("API 路径应正常发送：%v", err)
	}
	if reqs := f.requests(); len(reqs) != 1 {
		t.Fatalf("请求数 %d", len(reqs))
	}
}

// 异常大的 X-RateLimit-Reset 不能让 Server 停等好几年：恢复时间取 maxRetryAfterSeconds 的上限。
func TestRateLimitResetCapped(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	h := http.Header{}
	h.Set(headerRateLimitRemaining, "0")
	h.Set(headerRateLimitReset, "99999999999")
	kind, until, ok := headerRateLimit(h, now)
	if !ok || kind != RateLimitPrimary {
		t.Fatalf("kind = %v, ok = %v", kind, ok)
	}
	if want := now.Add(time.Duration(maxRetryAfterSeconds) * time.Second); !until.Equal(want) {
		t.Errorf("until = %v，期望 %v", until, want)
	}
}

func TestInstallationTokenSingleflight(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens" {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			writeTestJSON(w, http.StatusCreated, map[string]any{
				"token":      "tok-shared",
				"expires_at": time.Now().Add(time.Hour),
			})
			return
		}
		writeTestJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
	}))
	defer srv.Close()

	c := &Client{AppID: 42, Key: testKey(), APIURL: srv.URL, UploadURL: srv.URL}
	const workers = 5
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	go func() {
		defer wg.Done()
		results[0], errs[0] = c.installationToken(t.Context(), 7)
	}()
	<-entered
	for i := 1; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = c.installationToken(t.Context(), 7)
		}(i)
	}
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || results[i] != "tok-shared" {
			t.Fatalf("worker %d: tok=%q err=%v", i, results[i], errs[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("并发签发请求数 = %d，预期 1", got)
	}
}

func TestFindCheckRunPagination(t *testing.T) {
	t.Parallel()
	f, c, _ := newFakeAPI(t)
	page1 := make([]any, perPage)
	for i := range page1 {
		page1[i] = map[string]any{"id": i + 1, "name": "ci", "external_id": fmt.Sprintf("other-%d", i)}
	}
	f.handle("GET /repos/o/r/commits/abc/check-runs", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			writeTestJSON(w, http.StatusOK, map[string]any{"total_count": perPage + 1, "check_runs": page1})
		case "2":
			writeTestJSON(w, http.StatusOK, map[string]any{"total_count": perPage + 1, "check_runs": []any{
				map[string]any{"id": 999, "name": "ci", "external_id": "target-ext", "status": "completed"},
			}})
		default:
			writeTestJSON(w, http.StatusOK, map[string]any{"total_count": perPage + 1, "check_runs": []any{}})
		}
	})
	cr, err := c.Inst(1).FindCheckRun(t.Context(), "o/r", "abc", "ci", "target-ext", 0)
	if err != nil {
		t.Fatal(err)
	}
	if cr == nil || cr.ID != 999 {
		t.Fatalf("预期找到第 2 页的 CheckRun(999)，实际: %+v", cr)
	}
}
