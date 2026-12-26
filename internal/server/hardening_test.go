package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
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
