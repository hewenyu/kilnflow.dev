package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestServeHTTPDoesNotCallStartedOnBindError(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	called := false
	srv := &http.Server{Addr: ln.Addr().String(), ReadHeaderTimeout: time.Second}
	err = serveHTTP(t.Context(), srv, time.Millisecond, time.Second, func() { called = true }, func() {})
	if err == nil {
		t.Fatal("端口已占用时应返回监听错误")
	}
	if called {
		t.Fatal("监听失败前不应调用 started()")
	}
}

func TestRunLoopRecoversPanicAndRestarts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Server{log: slog.New(slog.DiscardHandler)}
	var runs atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runLoop(ctx, "test-loop", func(context.Context) {
			if runs.Add(1) == 1 {
				panic("boom")
			}
			cancel()
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runLoop 未能在 panic 后重启并退出")
	}
	if runs.Load() < 2 {
		t.Fatalf("期望重启至少执行 2 次，实际 %d", runs.Load())
	}
}

func TestServerMaxHeaderBytes(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		cfg: &Config{Listen: ln.Addr().String()},
		log: slog.New(slog.DiscardHandler),
	}
	srv := s.newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if srv.MaxHeaderBytes != maxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d，期望 %d", srv.MaxHeaderBytes, maxHeaderBytes)
	}
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("不应设全局 ReadTimeout/WriteTimeout：read=%s write=%s", srv.ReadTimeout, srv.WriteTimeout)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Oversized", strings.Repeat("a", maxHeaderBytes+4096))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("超长请求头状态码 = %d，期望 431", resp.StatusCode)
	}
}

func TestWarnInsecurePublicURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		url      string
		wantWarn bool
	}{
		{"http://kiln.example.com", true},
		{"http://192.168.1.10:8080", true},
		{"http://127.0.0.1:8080", false},
		{"http://localhost:8080", false},
		{"https://kiln.example.com", false},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		s := &Server{
			cfg: &Config{PublicURL: tc.url},
			log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})),
		}
		s.warnInsecurePublicURL()
		gotWarn := strings.Contains(buf.String(), "KILN_PUBLIC_URL 使用明文 HTTP")
		if gotWarn != tc.wantWarn {
			t.Errorf("PublicURL=%q warn=%v，期望 %v（日志：%q）", tc.url, gotWarn, tc.wantWarn, buf.String())
		}
	}
}

func TestServerSingletonLock(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, func(c *Config) { c.Listen = freeAddr(t) })
	ctx := t.Context()

	// 另一条连接已持有单实例启动锁时，Server.Run 应立即 fail-fast 退出。
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock, locked, err := store.TryAdvisoryLock(ctx, conn, serverSingletonLockKey)
	if err != nil || !locked {
		conn.Release()
		t.Fatalf("预占锁失败：locked=%v err=%v", locked, err)
	}
	if err := s.Run(ctx); err == nil || !strings.Contains(err.Error(), serverSingletonLockKey) {
		_ = unlock(ctx)
		conn.Release()
		t.Fatalf("单实例锁被占用时 Server.Run 应失败并指出锁名，实际 %v", err)
	}
	if err := unlock(ctx); err != nil {
		conn.Release()
		t.Fatal(err)
	}
	conn.Release()

	// 释放后 Server.Run 正常启动并持有该锁；退出后锁归还。
	runCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() { errCh <- s.Run(runCtx) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := tryGet(ctx, "http://"+s.cfg.Listen+"/healthz"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Server 未能在 10 秒内启动")
		}
		time.Sleep(15 * time.Millisecond)
	}

	probeConn, err := s.db.Acquire(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if u2, ok2, err := store.TryAdvisoryLock(ctx, probeConn, serverSingletonLockKey); err != nil || ok2 || u2 != nil {
		if u2 != nil {
			_ = u2(ctx)
		}
		probeConn.Release()
		cancel()
		t.Fatalf("Server 运行期间二次抢锁应失败：ok=%v err=%v", ok2, err)
	}
	probeConn.Release()

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Server.Run 退出错误：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Server.Run 未在 15 秒内退出")
	}

	afterConn, err := s.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer afterConn.Release()
	u3, ok3, err := store.TryAdvisoryLock(ctx, afterConn, serverSingletonLockKey)
	if err != nil || !ok3 {
		t.Fatalf("Server 退出后应释放单实例锁：ok=%v err=%v", ok3, err)
	}
	if err := u3(ctx); err != nil {
		t.Fatal(err)
	}
}

type slowChunkReader struct {
	chunks [][]byte
	delay  time.Duration
	idx    int
}

func (r *slowChunkReader) Read(p []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, io.EOF
	}
	if r.idx > 0 && r.delay > 0 {
		time.Sleep(r.delay)
	}
	n := copy(p, r.chunks[r.idx])
	r.chunks[r.idx] = r.chunks[r.idx][n:]
	if len(r.chunks[r.idx]) == 0 {
		r.idx++
	}
	return n, nil
}

func startHardeningTestServer(t *testing.T, readTimeout, acquireLongPoll time.Duration) (*Server, string) {
	t.Helper()
	s := newTestServer(t, func(c *Config) {
		if acquireLongPoll > 0 {
			c.AcquireLongPoll = acquireLongPoll
		}
	})
	s.readTimeout = readTimeout
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := s.newHTTPServer(logRequests(s.log, s.Handler()))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s, "http://" + ln.Addr().String()
}

func TestRPCRequestGate(t *testing.T) {
	t.Parallel()
	_, baseURL := startHardeningTestServer(t, 150*time.Millisecond, 0)

	t.Run("未认证携带超大或畸形body的Admin RPC在解码前返回401", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"超大body", bytes.Repeat([]byte("a"), maxAdminRPCMessage+4096)},
			{"畸形JSON", []byte("{not-json")},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+apiv1connect.AdminServiceListReposProcedure, bytes.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s 请求失败：%v", tc.name, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s 状态码 = %d，期望 401（解码前拒绝）", tc.name, resp.StatusCode)
			}
		}
	})

	t.Run("未认证携带超大或畸形body的Runner RPC在解码前返回401", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"超大body", bytes.Repeat([]byte("r"), maxRunnerRPCMessage+4096)},
			{"畸形JSON", []byte("{broken")},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+runnerv1connect.RunnerServiceAcquireProcedure, bytes.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s 请求失败：%v", tc.name, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s 状态码 = %d，期望 401（解码前拒绝）", tc.name, resp.StatusCode)
			}
		}
	})

	t.Run("Enroll与Authenticate免Bearer正常且超64KiB被拒", func(t *testing.T) {
		runnerClient := runnerv1connect.NewRunnerServiceClient(http.DefaultClient, baseURL)
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runnerClient.Enroll(t.Context(), connect.NewRequest(&runnerv1.EnrollRequest{
			Token: "invalid-token", Name: "r-test", PublicKey: pub,
		}))
		if connect.CodeOf(err) == connect.CodeUnauthenticated || err == nil {
			t.Fatalf("Enroll 免 Bearer 不应返回 CodeUnauthenticated：%v", err)
		}

		oversized := []byte(`{"token":"` + strings.Repeat("x", maxPublicAuthRPCMessage+1024) + `"}`)
		for _, proc := range []string{runnerv1connect.RunnerServiceEnrollProcedure, runnerv1connect.RunnerServiceAuthenticateProcedure} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+proc, bytes.NewReader(oversized))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s 请求失败：%v", proc, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("%s 超 64KiB（固定长度）状态码 = %d，期望 429（ResourceExhausted）", proc, resp.StatusCode)
			}

			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write(oversized)
				_ = pw.Close()
			}()
			creq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+proc, pr)
			if err != nil {
				t.Fatal(err)
			}
			creq.Header.Set("Content-Type", "application/json")
			cresp, cerr := http.DefaultClient.Do(creq)
			if cerr == nil {
				cresp.Body.Close()
				if cresp.StatusCode < http.StatusBadRequest {
					t.Fatalf("%s 超 64KiB（chunked）不应成功：status=%d", proc, cresp.StatusCode)
				}
			}
		}
	})
}

func TestRouteReadDeadlineAndExemptions(t *testing.T) {
	t.Parallel()
	s, baseURL := startHardeningTestServer(t, 150*time.Millisecond, 450*time.Millisecond)

	t.Run("慢速发送RPC与Web POST body超时断开", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			path        string
			contentType string
			headers     map[string]string
		}{
			{
				name:        "Admin RPC",
				path:        apiv1connect.AdminServiceListReposProcedure,
				contentType: "application/json",
				headers:     map[string]string{"Authorization": "Bearer " + testAdminToken},
			},
			{
				name:        "Web POST",
				path:        "/login",
				contentType: "application/x-www-form-urlencoded",
			},
		} {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte("partial"))
				time.Sleep(500 * time.Millisecond)
				_ = pw.Close()
			}()
			start := time.Now()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+tc.path, pr)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.contentType)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			elapsed := time.Since(start)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode < http.StatusBadRequest {
					t.Fatalf("%s 慢速请求体不应成功：status=%d", tc.name, resp.StatusCode)
				}
			}
			if elapsed > 2*time.Second {
				t.Fatalf("%s 慢速请求体耗时 %s，未在读超时后断开", tc.name, elapsed)
			}
		}
	})

	t.Run("Acquire长轮询超过rpcReadTimeout仍正常工作", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := auth.CreateEnrollToken(t.Context(), s.db, store.DefaultPool, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		runnerClient := runnerv1connect.NewRunnerServiceClient(http.DefaultClient, baseURL)
		enrolled, err := runnerClient.Enroll(t.Context(), connect.NewRequest(&runnerv1.EnrollRequest{
			Token: tok, Name: "longpoll-runner", PublicKey: pub,
			State: &runnerv1.RunnerState{Platforms: []string{"linux/amd64"}, Executors: []string{"host"}},
		}))
		if err != nil {
			t.Fatalf("Enroll 失败：%v", err)
		}
		ts := time.Now().Unix()
		nonce := "nonce-longpoll-test-0123456789"
		msg := fmt.Sprintf("kiln-runner-auth:%d:%d:%s", enrolled.Msg.RunnerId, ts, nonce)
		sig := ed25519.Sign(priv, []byte(msg))
		authed, err := runnerClient.Authenticate(t.Context(), connect.NewRequest(&runnerv1.AuthenticateRequest{
			RunnerId: enrolled.Msg.RunnerId, Timestamp: ts, Nonce: nonce, Signature: sig,
		}))
		if err != nil {
			t.Fatalf("Authenticate 失败：%v", err)
		}
		acqReq := connect.NewRequest(&runnerv1.AcquireRequest{
			MaxJobs: 1,
			State:   &runnerv1.RunnerState{Platforms: []string{"linux/amd64"}, Executors: []string{"host"}},
		})
		acqReq.Header().Set("Authorization", "Bearer "+authed.Msg.AccessToken)
		start := time.Now()
		resp, err := runnerClient.Acquire(t.Context(), acqReq)
		if err != nil {
			t.Fatalf("Acquire 长轮询不应因 rpcReadTimeout 失败：%v", err)
		}
		if len(resp.Msg.Jobs) != 0 {
			t.Fatalf("期望空分配，实际 %+v", resp.Msg.Jobs)
		}
		if elapsed := time.Since(start); elapsed < 350*time.Millisecond {
			t.Fatalf("Acquire 应等待满长轮询窗口，实际仅耗时 %s", elapsed)
		}
	})

	t.Run("CAS上传排除在rpcReadTimeout之外", func(t *testing.T) {
		payload := []byte("slow-cas-upload-chunk-1-and-chunk-2")
		digest := cas.Digest(payload)
		putURL := baseURL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)
		body := &slowChunkReader{
			chunks: [][]byte{payload[:12], payload[12:]},
			delay:  300 * time.Millisecond,
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, putURL, body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(payload))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("慢速 CAS 上传失败：%v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("CAS 上传状态码 = %d (%q)，期望 201", resp.StatusCode, string(b))
		}
	})
}
