package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestLoginRateLimiterAndReset(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	now := time.Unix(1700000000, 0)
	e.d.loginLimiter = newLoginLimiter(func() time.Time { return now })

	post := func(ip, tok string) *httptest.ResponseRecorder {
		form := url.Values{"token": {tok}}
		r := httptest.NewRequest(http.MethodPost, "https://kiln.example.com/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(uiHeader, "1")
		r.RemoteAddr = ip + ":1234"
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, r)
		return w
	}

	for i := range loginMaxFailures - 1 {
		wantStatus(t, fmt.Sprintf("第 %d 次错误 token", i+1), post("203.0.113.10", "wrong"), http.StatusUnauthorized)
	}
	wantRedirect(t, "达到上限前成功登录应重置计数", post("203.0.113.10", testAdminToken), "/")

	for i := range loginMaxFailures {
		wantStatus(t, fmt.Sprintf("重置后第 %d 次错误 token", i+1), post("203.0.113.10", "wrong"), http.StatusUnauthorized)
	}
	wantStatus(t, "超过上限后返回 429", post("203.0.113.10", testAdminToken), http.StatusTooManyRequests)
	wantRedirect(t, "其他 IP 不受影响", post("203.0.113.11", testAdminToken), "/")

	now = now.Add(loginFailureWindow + time.Second)
	wantRedirect(t, "窗口过期后恢复登录", post("203.0.113.10", testAdminToken), "/")
}

func TestLoginTrustedProxiesAndAuditIP(t *testing.T) {
	t.Parallel()

	postXFF := func(e *webEnv, remoteAddr, xff, tok string) *httptest.ResponseRecorder {
		form := url.Values{"token": {tok}}
		r := httptest.NewRequest(http.MethodPost, "https://kiln.example.com/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(uiHeader, "1")
		r.RemoteAddr = remoteAddr
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, r)
		return w
	}

	t.Run("未配置可信代理时忽略伪造 XFF", func(t *testing.T) {
		t.Parallel()
		e := newWebEnv(t)
		now := time.Unix(1700000000, 0)
		e.d.loginLimiter = newLoginLimiter(func() time.Time { return now })

		for i := range loginMaxFailures {
			xff := fmt.Sprintf("198.51.100.%d", i+1)
			wantStatus(t, fmt.Sprintf("第 %d 次伪造 XFF 错误登录", i+1), postXFF(e, "127.0.0.1:1234", xff, "wrong"), http.StatusUnauthorized)
		}
		wantStatus(t, "按 RemoteAddr 限流返回 429", postXFF(e, "127.0.0.1:1234", "203.0.113.9", testAdminToken), http.StatusTooManyRequests)
	})

	t.Run("配置可信代理后按真实客户端 IP 限流并记审计日志", func(t *testing.T) {
		t.Parallel()
		e := newWebEnv(t)
		now := time.Unix(1700000000, 0)
		e.d.loginLimiter = newLoginLimiter(func() time.Time { return now })
		e.d.cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

		for i := range loginMaxFailures {
			wantStatus(t, fmt.Sprintf("攻击者第 %d 次错密", i+1), postXFF(e, "127.0.0.1:1234", "198.51.100.7", "wrong"), http.StatusUnauthorized)
		}
		wantStatus(t, "攻击者 IP 被限流", postXFF(e, "127.0.0.1:1234", "198.51.100.7", testAdminToken), http.StatusTooManyRequests)
		wantRedirect(t, "管理员从另一 IP 正常登录", postXFF(e, "127.0.0.1:1234", "203.0.113.9", testAdminToken), "/")

		audits := e.audits("login")
		if len(audits) != 1 || audits[0].Detail["ip"] != "203.0.113.9" {
			t.Fatalf("登录审计日志应记录真实客户端 IP：%+v", audits)
		}
	})

	t.Run("多跳反代链含伪造前缀与非法项回退", func(t *testing.T) {
		t.Parallel()
		e := newWebEnv(t)
		e.d.cfg.TrustedProxies = []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("10.0.0.0/8"),
		}
		r := httptest.NewRequest(http.MethodPost, "https://kiln.example.com/login", nil)
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.42, 10.0.0.5")
		if got := e.d.clientIP(r); got != "203.0.113.42" {
			t.Fatalf("多跳 XFF 解析 = %q，期望 203.0.113.42", got)
		}

		r.Header.Set("X-Forwarded-For", "1.2.3.4, not-an-ip")
		if got := e.d.clientIP(r); got != "127.0.0.1" {
			t.Fatalf("非法 XFF 应回退 RemoteAddr，实际 = %q", got)
		}

		r.Header.Set("X-Forwarded-For", "10.0.0.2, 10.0.0.5")
		if got := e.d.clientIP(r); got != "127.0.0.1" {
			t.Fatalf("全为可信代理时应回退 RemoteAddr，实际 = %q", got)
		}
	})
}

func TestPostFormBodySizeLimit(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	oversized := "csrf=" + url.QueryEscape(e.alice.csrf) + "&reason=" + strings.Repeat("a", maxFormBodyBytes+100)
	r := httptest.NewRequest(http.MethodPost, "https://kiln.example.com/runs/1/cancel", strings.NewReader(oversized))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(uiHeader, "1")
	r.AddCookie(e.alice.cookie)
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	wantStatus(t, "超过 1 MiB 的表单 POST 应返回 400", w, http.StatusBadRequest)
}

func TestJobLogTail(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	mini := e.addRunner("mini", runnerOpts{})
	run := e.addRun(runOpts{state: store.RunActive})
	job := e.addJob(jobOpts{runID: run, state: store.JobRunning})
	att := e.addAttempt(job, mini, "")

	line := strings.Repeat("x", 99) + "\n"
	content := strings.Repeat(line, (2<<20)/len(line)+10)
	e.appendLog(att, content)

	w := e.get(e.bob, fmt.Sprintf("/jobs/%d/log?tail=1", job))
	wantStatus(t, "tail 日志请求", w, http.StatusOK)

	startStr := w.Header().Get("X-Log-Start")
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start <= 0 {
		t.Fatalf("X-Log-Start = %q，期望 > 0", startStr)
	}
	if content[start-1] != '\n' {
		t.Fatalf("X-Log-Start=%d 未对齐到换行边界（前一个字节为 %q）", start, content[start-1])
	}
	var got strings.Builder
	got.WriteString(w.Body.String())
	next, err := strconv.ParseInt(w.Header().Get("X-Next-Offset"), 10, 64)
	if err != nil || next <= start {
		t.Fatalf("X-Next-Offset = %q，期望 > %d", w.Header().Get("X-Next-Offset"), start)
	}
	for next < int64(len(content)) {
		rw := e.get(e.bob, fmt.Sprintf("/jobs/%d/log?offset=%d", job, next))
		wantStatus(t, "后续日志分片", rw, http.StatusOK)
		chunk := rw.Body.String()
		if len(chunk) == 0 {
			t.Fatalf("日志提前结束于 offset=%d，总长=%d", next, len(content))
		}
		got.WriteString(chunk)
		next, err = strconv.ParseInt(rw.Header().Get("X-Next-Offset"), 10, 64)
		if err != nil {
			t.Fatalf("后续 X-Next-Offset 无效：%q", rw.Header().Get("X-Next-Offset"))
		}
	}
	if got.String() != content[start:] {
		t.Fatalf("日志正文长度 = %d，期望与后缀长度 %d 一致", got.Len(), len(content[start:]))
	}
	if next != int64(len(content)) {
		t.Fatalf("最终 X-Next-Offset = %d，期望 %d", next, len(content))
	}
}
