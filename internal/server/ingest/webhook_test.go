package ingest

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
)

// postWebhook 直接调用 HandleWebhook，返回状态码。sig 为空时按 secret 计算正确的签名。
func postWebhook(t *testing.T, i *Ingester, headers map[string]string, body []byte) int {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	i.HandleWebhook(rec, req)
	return rec.Code
}

// TestHandleWebhook：签名校验失败返回 401，缺少头部返回 400，没有配置 GitHub App 返回 503；
// 通过校验的事件保存后返回 202，同一个 delivery 只保存一次（PLAN #7.2 第 1、2 步）。
func TestHandleWebhook(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	body := []byte(`{"action":"opened","installation":{"id":777}}`)
	good := gh.Sign([]byte(testSecret), body)
	tests := []struct {
		name     string
		headers  map[string]string
		body     []byte
		want     int
		saved    string // 期望保存的 delivery（空表示不保存）
		wantType string
	}{
		{
			name:    "签名错误",
			headers: map[string]string{gh.HeaderSignature: gh.Sign([]byte("other"), body), gh.HeaderDelivery: "bad-sig", gh.HeaderEvent: "pull_request"},
			body:    body, want: http.StatusUnauthorized,
		},
		{
			name:    "没有签名",
			headers: map[string]string{gh.HeaderDelivery: "no-sig", gh.HeaderEvent: "pull_request"},
			body:    body, want: http.StatusUnauthorized,
		},
		{
			name:    "签名不是 hex",
			headers: map[string]string{gh.HeaderSignature: "sha256=zz", gh.HeaderDelivery: "bad-hex", gh.HeaderEvent: "pull_request"},
			body:    body, want: http.StatusUnauthorized,
		},
		{
			name:    "内容被篡改",
			headers: map[string]string{gh.HeaderSignature: good, gh.HeaderDelivery: "tampered", gh.HeaderEvent: "pull_request"},
			body:    []byte(`{"action":"closed","installation":{"id":777}}`), want: http.StatusUnauthorized,
		},
		{
			name:    "缺少 delivery",
			headers: map[string]string{gh.HeaderSignature: good, gh.HeaderEvent: "pull_request"},
			body:    body, want: http.StatusBadRequest,
		},
		{
			name:    "缺少事件名",
			headers: map[string]string{gh.HeaderSignature: good, gh.HeaderDelivery: "no-event"},
			body:    body, want: http.StatusBadRequest,
		},
		{
			name:    "合法",
			headers: map[string]string{gh.HeaderSignature: good, gh.HeaderDelivery: "ok-1", gh.HeaderEvent: "pull_request"},
			body:    body, want: http.StatusAccepted, saved: "ok-1", wantType: "pull_request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := postWebhook(t, h.ing, tt.headers, tt.body); got != tt.want {
				t.Fatalf("状态码 %d，期望 %d", got, tt.want)
			}
			var n int
			if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM events WHERE delivery_id=$1`, tt.headers[gh.HeaderDelivery]).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 0}[tt.saved != ""]; n != want {
				t.Fatalf("保存了 %d 条事件，期望 %d", n, want)
			}
			if tt.saved == "" {
				return
			}
			var typ, action string
			if err := h.db.QueryRow(h.ctx, `SELECT event_type, action FROM events WHERE delivery_id=$1`, tt.saved).
				Scan(&typ, &action); err != nil {
				t.Fatal(err)
			}
			if typ != tt.wantType || action != "opened" {
				t.Fatalf("事件的索引列 = (%s, %s)，期望 (%s, opened)", typ, action, tt.wantType)
			}
		})
	}
}

// TestHandleWebhookDuplicateDelivery：GitHub 重复投递同一个 delivery 时只保存第一次的内容，仍然返回 202。
func TestHandleWebhookDuplicateDelivery(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first := map[string]any{"zen": "first"}
	h.send("ping", "dup", first)
	h.send("ping", "dup", map[string]any{"zen": "second"})
	var n int
	var zen string
	if err := h.db.QueryRow(h.ctx, `SELECT count(*), max(payload->>'zen') FROM events WHERE delivery_id='dup'`).Scan(&n, &zen); err != nil {
		t.Fatal(err)
	}
	if n != 1 || zen != "first" {
		t.Fatalf("重复投递后有 %d 条记录，payload.zen = %q；期望 1 条、保留 first", n, zen)
	}
	h.process()
	if e := h.event("dup"); !e.Processed || e.Result != "ping" {
		t.Fatalf("ping 事件 = %+v，期望已处理、结果为 ping", e)
	}
}

// TestHandleWebhookKicksIngest：保存事件后立即唤醒处理循环。
func TestHandleWebhookKicksIngest(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.send("ping", h.newDelivery(), map[string]any{})
	select {
	case <-h.hub.Ingest():
	default:
		t.Fatal("保存 webhook 后没有唤醒事件处理循环")
	}
}

// TestHandleWebhookNoGitHubApp：没有配置 GitHub App 时 webhook 返回 503，不保存事件。
func TestHandleWebhookNoGitHubApp(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *harnessOpts) { o.noGitHub = true })
	body := []byte(`{}`)
	code := postWebhook(t, h.ing, map[string]string{
		gh.HeaderSignature: gh.Sign([]byte(testSecret), body), gh.HeaderDelivery: "x", gh.HeaderEvent: "ping",
	}, body)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 %d，期望 503", code)
	}
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("保存了 %d 条事件，期望 0", n)
	}
}

// TestUnparsablePayload：签名正确但 payload 的结构不对（例如是数组）时照样保存，处理时丢弃并记录原因，不重试。
func TestUnparsablePayload(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	body := []byte(`[1, 2]`)
	code := postWebhook(t, h.ing, map[string]string{
		gh.HeaderSignature: gh.Sign([]byte(testSecret), body), gh.HeaderDelivery: "garbage", gh.HeaderEvent: "push",
	}, body)
	if code != http.StatusAccepted {
		t.Fatalf("状态码 %d，期望 202", code)
	}
	h.process()
	if e := h.event("garbage"); !e.Processed || e.Attempts != 0 || !strings.Contains(e.Result, "无法解析") {
		t.Fatalf("事件 = %+v，期望直接丢弃并说明无法解析", e)
	}
}

// TestIngestRetryBackoff：处理失败（非限流）时按 5·2^n 秒退避重试，失败 eventMaxTries 次后放弃并记为 failed。
func TestIngestRetryBackoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// 指向不存在的 commit：规划时读取 git tree 返回 404，属于普通失败
	missing := strings.Repeat("ab", 20)
	d := h.newDelivery()
	h.send("push", d, h.pushPayload(h.demo, "refs/heads/main", gitref.ZeroSHA, missing))
	before := time.Now()
	h.process()
	e := h.event(d)
	if e.Processed || e.Attempts != 1 || !strings.Contains(e.Error, "git tree") {
		t.Fatalf("第一次失败后 = %+v，期望未处理、attempts=1、记录错误", e)
	}
	// 第 1 次失败后等待 5·2^1 = 10 秒
	if wait := e.NextAttempt.Sub(before); wait < 9*time.Second || wait > 25*time.Second {
		t.Fatalf("第一次失败后等待 %s，期望约 10 秒", wait)
	}
	// 还没到重试时间：不会再处理
	h.process()
	if e2 := h.event(d); e2.Attempts != 1 {
		t.Fatalf("没到重试时间就重试了：%+v", e2)
	}
	// 已经失败 eventMaxTries-1 次：再失败一次后放弃
	h.exec(`UPDATE events SET attempts=$2, next_attempt_at=now() WHERE delivery_id=$1`, d, eventMaxTries-1)
	h.process()
	e = h.event(d)
	if !e.Processed || e.Result != "failed" || e.Attempts != eventMaxTries || e.Error == "" {
		t.Fatalf("超过次数后 = %+v，期望已处理、result=failed、attempts=%d", e, eventMaxTries)
	}
}

// TestDeferRateLimited：GitHub 限流时事件推迟到恢复时间，不计入重试次数；同一 installation 的其他事件
// 不再发出请求、随之推迟。恢复后照常处理，同一次推送的两个 delivery 只产生一个 run（dedupe_key）。
func TestDeferRateLimited(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	sha := h.git.head("main")
	until := time.Now().Add(time.Hour)
	h.fake.SetRateLimit(h.fake.InstallationID, &fakegithub.RateLimit{Status: http.StatusForbidden, Primary: true, Until: until})

	d1, d2 := h.newDelivery(), h.newDelivery()
	h.send("push", d1, h.pushPayload(h.demo, "refs/heads/main", gitref.ZeroSHA, sha))
	h.process()
	e := h.event(d1)
	if e.Processed || e.Attempts != 0 || !strings.Contains(e.Error, "等待 GitHub 限流恢复") {
		t.Fatalf("限流后 = %+v，期望未处理、attempts=0、说明等待限流恢复", e)
	}
	if e.NextAttempt.Before(until.Add(-2 * time.Second)) {
		t.Fatalf("推迟到 %s，期望不早于限流恢复时间 %s", e.NextAttempt, until)
	}
	limited := h.fake.RequestCount(h.fake.InstallationID)

	// 同一 installation 的另一个事件：不再向 GitHub 发请求，直接推迟
	h.send("push", d2, h.pushPayload(h.demo, "refs/heads/main", gitref.ZeroSHA, sha))
	h.process()
	if e := h.event(d2); e.Processed || e.Attempts != 0 || !strings.Contains(e.Error, "限流") {
		t.Fatalf("第二个事件 = %+v，期望推迟", e)
	}
	if got := h.fake.RequestCount(h.fake.InstallationID); got.Total != limited.Total {
		t.Fatalf("限流期间又发出了 %d 个请求", got.Total-limited.Total)
	}

	// 恢复：取消模拟限流，换用没有限流状态的客户端，把事件提前到现在
	h.fake.SetRateLimit(h.fake.InstallationID, nil)
	h.resetGitHubClient()
	h.exec(`UPDATE events SET next_attempt_at=now()`)
	h.process()
	for _, d := range []string{d1, d2} {
		if e := h.event(d); !e.Processed || e.Error != "" {
			t.Fatalf("恢复后事件 %s = %+v，期望处理完成", d, e)
		}
	}
	if r := h.lastRun(demoRepoID, 1); r.SHA != sha {
		t.Fatalf("run 的 sha = %s，期望 %s", r.SHA, sha)
	}
}

// TestIngestSlowStillPersists：处理耗时超过 eventStateTimeout 时结果仍落盘（成功与失败）。
// 记录结果的 context 必须在处理返回之后才创建，否则慢处理会把它耗光，状态写不进去、下一轮只能重放。
func TestIngestSlowStillPersists(t *testing.T) {
	t.Parallel()
	const slow = 200 * time.Millisecond
	t.Run("慢成功", func(t *testing.T) {
		h := newHarness(t)
		h.ing.stateTimeout = 50 * time.Millisecond
		// 模拟 GitHub 的接口延迟响应，让整个处理超过 stateTimeout
		h.setIntercept(func(http.ResponseWriter, *http.Request) bool {
			time.Sleep(slow)
			return false
		})
		sha := h.git.head("main")
		d := h.newDelivery()
		h.send("push", d, h.pushPayload(h.demo, "refs/heads/main", gitref.ZeroSHA, sha))
		h.process()
		if e := h.event(d); !e.Processed || e.Error != "" {
			t.Fatalf("慢成功后 = %+v，期望处理完成", e)
		}
	})
	t.Run("慢失败", func(t *testing.T) {
		h := newHarness(t)
		h.ing.stateTimeout = 50 * time.Millisecond
		h.setIntercept(func(http.ResponseWriter, *http.Request) bool {
			time.Sleep(slow)
			return false
		})
		missing := strings.Repeat("ab", 20)
		d := h.newDelivery()
		h.send("push", d, h.pushPayload(h.demo, "refs/heads/main", gitref.ZeroSHA, missing))
		h.process()
		e := h.event(d)
		if e.Processed || e.Attempts != 1 || e.Error == "" {
			t.Fatalf("慢失败后 = %+v，期望未处理、attempts=1、记录错误", e)
		}
	})
}

// TestRunLoop：Run 在保存 webhook 后被唤醒并处理事件，ctx 结束后返回。
func TestRunLoop(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ing.Run(ctx)
	}()
	d := h.newDelivery()
	h.send("ping", d, map[string]any{})
	deadline := time.Now().Add(10 * time.Second)
	for !h.event(d).Processed {
		if time.Now().After(deadline) {
			t.Fatal("Run 没有在 10 秒内处理事件")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ctx 结束后 Run 没有返回")
	}
}

// TestHandleWebhookTooLarge：请求体超过上限时返回 413、不保存。截断的请求体签名也校验不过，
// 如果按截断后的内容处理会报 401，发送方会误以为凭据有问题。
func TestHandleWebhookTooLarge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	body := make([]byte, maxWebhookBody+1)
	headers := map[string]string{
		gh.HeaderSignature: gh.Sign([]byte(testSecret), body), gh.HeaderDelivery: "too-large", gh.HeaderEvent: "push",
	}
	if got := postWebhook(t, h.ing, headers, body); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("状态码 %d，期望 %d", got, http.StatusRequestEntityTooLarge)
	}
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM events WHERE delivery_id='too-large'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("超限的请求体不应保存，实际保存了 %d 条", n)
	}
}

type trackingBody struct {
	reads atomic.Int64
	r     io.Reader
}

func (b *trackingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.r.Read(p)
}

func (b *trackingBody) Close() error { return nil }

func TestHandleWebhookPreReadGuardsAndConcurrency(t *testing.T) {
	t.Parallel()
	newIng := func() *Ingester {
		return New(Config{WebhookSecret: testSecret}, Deps{GitHub: &gh.Client{}})
	}

	t.Run("声明超长 Content-Length 读体前直接 413", func(t *testing.T) {
		ing := newIng()
		tb := &trackingBody{r: bytes.NewReader([]byte("{}"))}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", tb)
		req.ContentLength = maxWebhookBody + 1
		rec := httptest.NewRecorder()
		ing.HandleWebhook(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("状态码 %d，期望 413", rec.Code)
		}
		if tb.reads.Load() != 0 {
			t.Fatalf("超限 Content-Length 不应读取请求体，实际读取 %d 次", tb.reads.Load())
		}
	})

	t.Run("缺少或格式错误的签名读体前直接 401", func(t *testing.T) {
		ing := newIng()
		for _, sig := range []string{"", "sha256=nothex", "sha1=" + strings.Repeat("a", 64)} {
			tb := &trackingBody{r: bytes.NewReader([]byte(`{"huge":true}`))}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", tb)
			req.ContentLength = 13
			if sig != "" {
				req.Header.Set(gh.HeaderSignature, sig)
			}
			rec := httptest.NewRecorder()
			ing.HandleWebhook(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("sig=%q 状态码 %d，期望 401", sig, rec.Code)
			}
			if tb.reads.Load() != 0 {
				t.Fatalf("sig=%q 非法签名不应读取请求体，实际读取 %d 次", sig, tb.reads.Load())
			}
		}
	})

	t.Run("缺少 delivery 或 event 读体前直接 400", func(t *testing.T) {
		ing := newIng()
		body := []byte(`{"action":"opened"}`)
		sig := gh.Sign([]byte(testSecret), body)
		for _, hdrs := range []map[string]string{
			{gh.HeaderSignature: sig, gh.HeaderEvent: "push"},
			{gh.HeaderSignature: sig, gh.HeaderDelivery: "d-1"},
		} {
			tb := &trackingBody{r: bytes.NewReader(body)}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", tb)
			req.ContentLength = int64(len(body))
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			ing.HandleWebhook(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 %d，期望 400", rec.Code)
			}
			if tb.reads.Load() != 0 {
				t.Fatalf("缺少必需头不应读取请求体，实际读取 %d 次", tb.reads.Load())
			}
		}
	})

	t.Run("并发读体达到上限时返回 429", func(t *testing.T) {
		ing := newIng()
		ing.webhookReadSem = make(chan struct{}, 1)
		ing.webhookReadSem <- struct{}{}
		defer func() { <-ing.webhookReadSem }()

		body := []byte(`{"action":"opened"}`)
		tb := &trackingBody{r: bytes.NewReader(body)}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", tb)
		req.ContentLength = int64(len(body))
		req.Header.Set(gh.HeaderSignature, gh.Sign([]byte(testSecret), body))
		req.Header.Set(gh.HeaderDelivery, "busy-1")
		req.Header.Set(gh.HeaderEvent, "push")
		rec := httptest.NewRecorder()
		ing.HandleWebhook(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("并发占满应返回 429，实际 %d", rec.Code)
		}
		if tb.reads.Load() != 0 {
			t.Fatalf("被限流时不应读取请求体，实际读取 %d 次", tb.reads.Load())
		}
	})

	t.Run("验签后落库信号量与读体隔离", func(t *testing.T) {
		ing := newIng()
		ing.webhookSem = make(chan struct{}, 1)
		ing.webhookSem <- struct{}{}
		defer func() { <-ing.webhookSem }()

		body := []byte(`{"action":"opened"}`)
		badReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(body))
		badReq.Header.Set(gh.HeaderSignature, gh.Sign([]byte("wrong-secret"), body))
		badReq.Header.Set(gh.HeaderDelivery, "bad-1")
		badReq.Header.Set(gh.HeaderEvent, "push")
		badRec := httptest.NewRecorder()
		ing.HandleWebhook(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("验签失败不应占用落库信号量，期望 401，实际 %d", badRec.Code)
		}

		goodReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(body))
		goodReq.Header.Set(gh.HeaderSignature, gh.Sign([]byte(testSecret), body))
		goodReq.Header.Set(gh.HeaderDelivery, "good-busy-1")
		goodReq.Header.Set(gh.HeaderEvent, "push")
		goodRec := httptest.NewRecorder()
		ing.HandleWebhook(goodRec, goodReq)
		if goodRec.Code != http.StatusTooManyRequests {
			t.Fatalf("验签通过但落库信号量满应返回 429，实际 %d", goodRec.Code)
		}
	})
}

func TestHandleWebhookReadTimeoutAndIsolation(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.ing.readTimeout = 150 * time.Millisecond
	h.ing.webhookReadSem = make(chan struct{}, 2)
	h.ing.webhookSem = make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(h.ing.HandleWebhook))
	t.Cleanup(srv.Close)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })

	slowDone := make(chan int, 1)
	slowErr := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/webhook", pr)
		if err != nil {
			slowErr <- err
			return
		}
		req.Header.Set(gh.HeaderSignature, "sha256="+strings.Repeat("a", 64))
		req.Header.Set(gh.HeaderDelivery, "slow-unauth")
		req.Header.Set(gh.HeaderEvent, "push")
		resp, err := srv.Client().Do(req)
		if err != nil {
			slowErr <- err
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		slowDone <- resp.StatusCode
	}()

	if _, err := pw.Write([]byte(`{"partial":`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(h.ing.webhookReadSem) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("慢请求未进入读体阶段")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(h.ing.webhookSem) != 0 {
		t.Fatalf("未认证慢读不应占用落库信号量 webhookSem，当前占用 %d", len(h.ing.webhookSem))
	}

	goodBody := []byte(`{"zen":"fast"}`)
	goodReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/webhook", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatal(err)
	}
	goodReq.Header.Set(gh.HeaderSignature, gh.Sign([]byte(testSecret), goodBody))
	goodReq.Header.Set(gh.HeaderDelivery, "fast-valid")
	goodReq.Header.Set(gh.HeaderEvent, "ping")
	goodResp, err := srv.Client().Do(goodReq)
	if err != nil {
		t.Fatal(err)
	}
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusAccepted {
		t.Fatalf("合法 webhook 状态码 = %d，期望 202", goodResp.StatusCode)
	}

	select {
	case err := <-slowErr:
		t.Fatalf("慢请求失败：%v", err)
	case code := <-slowDone:
		if code != http.StatusRequestTimeout {
			t.Fatalf("慢请求状态码 = %d，期望 408", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("慢请求未在读超时后返回")
	}

	if got := len(h.ing.webhookReadSem); got != 0 {
		t.Fatalf("慢请求超时后未释放 webhookReadSem，残留 %d", got)
	}
	var saved int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM events WHERE delivery_id='slow-unauth'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != 0 {
		t.Fatalf("超时的未认证请求不应落库，实际保存 %d 条", saved)
	}
}

func TestHandleWebhookFixedContentLengthSlowloris(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.ing.readTimeout = 150 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(h.ing.HandleWebhook))
	t.Cleanup(srv.Close)

	t.Run("固定 Content-Length 慢读在超时后返回 408 不挂起", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		rawReq := "POST /webhook HTTP/1.1\r\n" +
			"Host: " + srv.Listener.Addr().String() + "\r\n" +
			"Content-Length: 100\r\n" +
			gh.HeaderSignature + ": sha256=" + strings.Repeat("b", 64) + "\r\n" +
			gh.HeaderDelivery + ": fixed-slow-1\r\n" +
			gh.HeaderEvent + ": push\r\n" +
			"\r\n" +
			`{"partial":`
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("读取 408 响应失败：%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("状态码 = %d，期望 408", resp.StatusCode)
		}
		if !resp.Close {
			t.Fatal("408 响应应设置 Connection: close")
		}
		if got := len(h.ing.webhookReadSem); got != 0 {
			t.Fatalf("超时后未释放 webhookReadSem，残留 %d", got)
		}
	})

	t.Run("固定 Content-Length 非法签名且不发 body 立即返回 401 不挂起", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		rawReq := "POST /webhook HTTP/1.1\r\n" +
			"Host: " + srv.Listener.Addr().String() + "\r\n" +
			"Content-Length: 100\r\n" +
			gh.HeaderSignature + ": sha256=bad\r\n" +
			gh.HeaderDelivery + ": fixed-unauth-1\r\n" +
			gh.HeaderEvent + ": push\r\n" +
			"\r\n"
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("读取 401 响应失败：%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d，期望 401", resp.StatusCode)
		}
		if !resp.Close {
			t.Fatal("读体前早拒 401 响应应设置 Connection: close")
		}
	})
}

func TestHandleWebhookStreamingSpillAndCleanup(t *testing.T) {
	t.Parallel()
	if maxWebhookReadInflight != 8 {
		t.Fatalf("maxWebhookReadInflight = %d，期望 8", maxWebhookReadInflight)
	}
	assertNoLeftoverTemp := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("不应残留临时文件，实际 %d 个", len(entries))
		}
	}

	t.Run("正常小包不溢写并成功落库", func(t *testing.T) {
		h := newHarness(t)
		tmpDir := t.TempDir()
		h.ing.webhookTempDir = tmpDir
		body := []byte(`{"action":"opened","small":true}`)
		code := postWebhook(t, h.ing, map[string]string{
			gh.HeaderSignature: gh.Sign([]byte(testSecret), body),
			gh.HeaderDelivery:  "spill-small-1",
			gh.HeaderEvent:     "pull_request",
		}, body)
		if code != http.StatusAccepted {
			t.Fatalf("状态码 = %d，期望 202", code)
		}
		assertNoLeftoverTemp(t, tmpDir)
	})

	t.Run("合法大于1MiB大包溢写临时文件后落库并清理", func(t *testing.T) {
		h := newHarness(t)
		tmpDir := t.TempDir()
		h.ing.webhookTempDir = tmpDir
		pad := strings.Repeat("x", webhookMemorySpillThreshold+64*1024)
		body := []byte(`{"action":"synchronize","pad":"` + pad + `"}`)
		code := postWebhook(t, h.ing, map[string]string{
			gh.HeaderSignature: gh.Sign([]byte(testSecret), body),
			gh.HeaderDelivery:  "spill-large-valid",
			gh.HeaderEvent:     "pull_request",
		}, body)
		if code != http.StatusAccepted {
			t.Fatalf("状态码 = %d，期望 202", code)
		}
		var action string
		var payloadLen int
		if err := h.db.QueryRow(h.ctx, `SELECT action, length(payload::text) FROM events WHERE delivery_id='spill-large-valid'`).
			Scan(&action, &payloadLen); err != nil {
			t.Fatal(err)
		}
		if action != "synchronize" || payloadLen < webhookMemorySpillThreshold {
			t.Fatalf("落库异常：action=%q len=%d", action, payloadLen)
		}
		assertNoLeftoverTemp(t, tmpDir)
	})

	t.Run("伪造合法格式签名头的大包返回401关闭连接且无残留临时文件", func(t *testing.T) {
		h := newHarness(t)
		tmpDir := t.TempDir()
		h.ing.webhookTempDir = tmpDir
		pad := strings.Repeat("y", webhookMemorySpillThreshold+128*1024)
		body := []byte(`{"action":"opened","pad":"` + pad + `"}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(body))
		req.Header.Set(gh.HeaderSignature, "sha256="+strings.Repeat("a", 64))
		req.Header.Set(gh.HeaderDelivery, "spill-large-forged")
		req.Header.Set(gh.HeaderEvent, "pull_request")
		rec := httptest.NewRecorder()
		h.ing.HandleWebhook(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d，期望 401", rec.Code)
		}
		if got := rec.Header().Get("Connection"); !strings.EqualFold(got, "close") {
			t.Fatalf("验签失败应关闭连接，Connection=%q", got)
		}
		var n int
		if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM events WHERE delivery_id='spill-large-forged'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("未认证大包不应落库，实际 %d 条", n)
		}
		assertNoLeftoverTemp(t, tmpDir)
	})

	t.Run("chunked 超过25MiB返回413且无残留临时文件", func(t *testing.T) {
		h := newHarness(t)
		tmpDir := t.TempDir()
		h.ing.webhookTempDir = tmpDir
		body := bytes.Repeat([]byte("z"), maxWebhookBody+1024)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(body))
		req.ContentLength = -1
		req.Header.Set(gh.HeaderSignature, "sha256="+strings.Repeat("c", 64))
		req.Header.Set(gh.HeaderDelivery, "spill-over-25m")
		req.Header.Set(gh.HeaderEvent, "push")
		rec := httptest.NewRecorder()
		h.ing.HandleWebhook(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("状态码 = %d，期望 413", rec.Code)
		}
		assertNoLeftoverTemp(t, tmpDir)
	})
}

func TestConfigWebhookTempDirAndCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	staleFile := filepath.Join(dir, webhookTempPrefix+"stale-123")
	keepFile := filepath.Join(dir, "other-file.tmp")
	keepDir := filepath.Join(dir, webhookTempPrefix+"dir")
	if err := os.WriteFile(staleFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(keepDir, 0o700); err != nil {
		t.Fatal(err)
	}

	ing := New(Config{WebhookSecret: testSecret, WebhookTempDir: dir}, Deps{})
	if ing.webhookTempDir != dir {
		t.Fatalf("webhookTempDir = %q，期望 %q", ing.webhookTempDir, dir)
	}
	if err := CleanupWebhookTempFiles(dir); err != nil {
		t.Fatalf("CleanupWebhookTempFiles：%v", err)
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("残留 webhook 临时文件应被清理：err=%v", err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("非 webhook 临时文件不应被删除：%v", err)
	}
	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("同名目录不应被删除：%v", err)
	}
	if err := CleanupWebhookTempFiles(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("不存在的目录清理应返回 nil：%v", err)
	}
}
