package server

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
