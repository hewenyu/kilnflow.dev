package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestSingletonLockHeartbeatDetectsTermination(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	s := newTestServer(t, func(c *Config) { c.Listen = freeAddr(t) })
	s.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
	s.singletonHeartbeat = 50 * time.Millisecond

	ctx := t.Context()
	errCh := make(chan error, 1)
	go func() { errCh <- s.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := tryGet(ctx, "http://"+s.cfg.Listen+"/healthz"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Server 未能在 10 秒内启动")
		}
		time.Sleep(15 * time.Millisecond)
	}

	var lockPID int32
	if err := s.db.QueryRow(ctx, `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory'
		  AND objsubid = 1
		  AND granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND classid = ((hashtextextended($1, 0) >> 32) & 4294967295)::oid
		  AND objid = (hashtextextended($1, 0) & 4294967295)::oid`,
		serverSingletonLockKey).Scan(&lockPID); err != nil {
		t.Fatalf("未在 pg_locks 中找到单实例锁持有者：%v", err)
	}

	var terminated bool
	if err := s.db.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, lockPID).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("终止持锁后端失败：terminated=%v err=%v", terminated, err)
	}

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), serverSingletonLockKey) {
			t.Fatalf("持锁连接被终止后 Server.Run 应返回单实例锁丢失错误，实际 %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Server.Run 未在心跳周期内检测到失锁并退出")
	}

	if !strings.Contains(logBuf.String(), "单实例启动锁心跳检测失败") {
		t.Fatalf("失锁退出应记录 ERROR 日志，实际：%q", logBuf.String())
	}
	if _, err := tryGet(ctx, "http://"+s.cfg.Listen+"/healthz"); err == nil {
		t.Fatal("失锁退出后 HTTP 服务应已停止")
	}
}

func TestSingletonLockSkipsUnlockOnBackgroundShutdownTimeout(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	s := newTestServer(t, func(c *Config) { c.Listen = freeAddr(t) })
	s.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s.bgShutdownWait = 60 * time.Millisecond

	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.outboxWorker.Handle("test.hang", func(context.Context, []byte) error {
		close(entered)
		<-release
		return nil
	})
	if _, err := s.db.Exec(t.Context(), `INSERT INTO outbox (kind, dedupe_key, payload) VALUES ('test.hang', 'hang-1', '{}')`); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Run(runCtx) }()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("阻塞任务未启动")
	}
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("后台退出超时应跳过主动解锁并正常返回，实际 err=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Server.Run 在后台退出超时后未返回")
	}
	if !strings.Contains(logBuf.String(), "跳过主动释放单实例锁") {
		t.Fatalf("应记录跳过主动释放单实例锁的告警日志，实际：%q", logBuf.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	var lock *store.AdvisoryLock
	for {
		var ok bool
		var err error
		lock, ok, err = store.AcquireAdvisoryLock(t.Context(), s.db, serverSingletonLockKey)
		if err != nil {
			t.Fatalf("退出并销毁锁连接后重新抢锁报错：%v", err)
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("退出并销毁锁连接后 5s 内未能重新抢锁")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := lock.Check(t.Context()); err != nil {
		t.Fatalf("持锁期间 Check 应通过：%v", err)
	}
	if err := lock.Release(t.Context()); err != nil {
		t.Fatalf("释放测试锁失败：%v", err)
	}
}
