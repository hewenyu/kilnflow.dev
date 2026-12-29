package gitread

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedCache(t *testing.T) {
	c := newBoundedCache[int](2, 0, nil)
	c.Put("a", 1)
	c.Put("b", 2)
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = %d, %v", v, ok)
	}
	c.Put("c", 3)
	if _, ok := c.Get("a"); ok {
		t.Fatal("缓存满后应淘汰最早的旧条目")
	}
	if v, ok := c.Get("c"); !ok || v != 3 {
		t.Fatalf("Get(c) = %d, %v", v, ok)
	}
}

func TestBoundedCacheGetOrLoad(t *testing.T) {
	t.Parallel()
	c := newBoundedCache[string](4, 0, nil)
	calls := 0
	boom := errors.New("boom")
	fail := true
	load := func(context.Context) (string, error) {
		calls++
		if fail {
			return "", boom
		}
		return "v", nil
	}

	// 读取失败：返回错误，不缓存，下一次重新读取
	if _, err := c.getOrLoad(t.Context(), "k", load); !errors.Is(err, boom) {
		t.Fatalf("读取失败时应返回 load 的错误，实际 %v", err)
	}
	if _, ok := c.Get("k"); ok {
		t.Fatal("读取失败的结果不应缓存")
	}
	fail = false
	for i := range 3 {
		v, err := c.getOrLoad(t.Context(), "k", load)
		if err != nil || v != "v" {
			t.Fatalf("第 %d 次 getOrLoad = %q, %v", i+1, v, err)
		}
	}
	// 一次失败加一次成功；之后都命中缓存
	if calls != 2 {
		t.Fatalf("load 调用了 %d 次，期望 2 次（失败一次、成功一次，之后命中缓存）", calls)
	}
}

func TestBoundedCacheSingleflightContextIsolation(t *testing.T) {
	t.Parallel()

	t.Run("首个调用者取消不影响等待者", func(t *testing.T) {
		t.Parallel()
		c := newBoundedCache[string](4, 0, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		load := func(ctx context.Context) (string, error) {
			calls.Add(1)
			close(started)
			<-release
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return "ok", nil
		}

		ctxA, cancelA := context.WithCancel(t.Context())
		errA := make(chan error, 1)
		go func() {
			_, err := c.getOrLoad(ctxA, "k1", load)
			errA <- err
		}()
		<-started

		resB := make(chan struct {
			v   string
			err error
		}, 1)
		go func() {
			v, err := c.getOrLoad(t.Context(), "k1", load)
			resB <- struct {
				v   string
				err error
			}{v, err}
		}()

		// 等 B 挂载到同一个 inflight 后取消 A。
		time.Sleep(20 * time.Millisecond)
		cancelA()
		select {
		case err := <-errA:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("A 取消后应返回 context.Canceled，实际 %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("A 取消后未立即返回")
		}

		close(release)
		select {
		case got := <-resB:
			if got.err != nil || got.v != "ok" {
				t.Fatalf("B 应拿到共享结果 ok，实际 (%q, %v)", got.v, got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("B 等待共享加载超时")
		}
		if calls.Load() != 1 {
			t.Fatalf("共享加载应只执行 1 次，实际 %d", calls.Load())
		}
	})

	t.Run("等待者自身取消立即返回不影响首个调用者", func(t *testing.T) {
		t.Parallel()
		c := newBoundedCache[string](4, 0, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		load := func(context.Context) (string, error) {
			close(started)
			<-release
			return "val", nil
		}

		resA := make(chan struct {
			v   string
			err error
		}, 1)
		go func() {
			v, err := c.getOrLoad(t.Context(), "k2", load)
			resA <- struct {
				v   string
				err error
			}{v, err}
		}()
		<-started

		ctxB, cancelB := context.WithCancel(t.Context())
		errB := make(chan error, 1)
		go func() {
			_, err := c.getOrLoad(ctxB, "k2", load)
			errB <- err
		}()
		time.Sleep(20 * time.Millisecond)
		cancelB()
		select {
		case err := <-errB:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("B 取消后应返回 context.Canceled，实际 %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("B 取消后未立即返回")
		}

		close(release)
		select {
		case got := <-resA:
			if got.err != nil || got.v != "val" {
				t.Fatalf("A 应拿到结果 val，实际 (%q, %v)", got.v, got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("A 等待加载超时")
		}
	})

	t.Run("共享读取受独立超时约束", func(t *testing.T) {
		t.Parallel()
		c := newBoundedCache[string](4, 0, nil)
		c.loadTimeout = 30 * time.Millisecond
		_, err := c.getOrLoad(t.Context(), "k3", func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("共享加载超时应返回 DeadlineExceeded，实际 %v", err)
		}
	})
}

// TestIsFullSHA：只有 40 位小写十六进制算完整 sha（分支名、短 sha、大写都不算）。
