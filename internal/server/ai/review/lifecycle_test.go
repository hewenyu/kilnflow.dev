package review

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// 同步规划的限制：同一去重键的规划在进程内串行，拿锁后二次查库复用已提交的请求；
// 等待锁受总预算约束，服务关闭时立即中断；锁条目用完即回收。

// TestConcurrentPlanCreatesOnce：同一个事件的两个并发规划只有一个新建请求，另一个拿到已提交的请求。
func TestConcurrentPlanCreatesOnce(t *testing.T) {
	h := newHarness(t)
	base := h.enableReview(reviewConfig)
	head := h.commitOn(featureRef, map[string]string{"f.go": "package f\n"}, "feature")

	ids := make([]int64, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 每个调用各自构造事件，避免共享可变状态。
			ids[i], errs[i] = h.rev.PlanEvent(h.ctx, h.prEvent("opened", head, base))
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发规划 %d：%v", i, err)
		}
	}
	if (ids[0] == 0) == (ids[1] == 0) {
		t.Fatalf("应恰好一个调用新建请求：%d / %d", ids[0], ids[1])
	}
	if n := h.queryInt(`SELECT count(*) FROM ai_requests WHERE repo_id=$1`, testRepoID); n != 1 {
		t.Fatalf("应只有一个请求，实际 %d", n)
	}
}

// TestKeyedLocks：按 key 串行、等待可取消、条目在最后一个使用者结束后回收。
func TestKeyedLocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newKeyedLocks()
	unlock, err := l.acquire(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	// 第二个调用要等：ctx 取消后返回错误，不持有锁。
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := l.acquire(waitCtx, "k"); err == nil {
		t.Fatal("锁被持有时等待应受 ctx 约束")
	}
	// 不同的 key 互不影响。
	other, err := l.acquire(ctx, "other")
	if err != nil {
		t.Fatalf("不同的 key 不应互相阻塞：%v", err)
	}
	other()
	unlock()
	l.mu.Lock()
	n := len(l.m)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("锁条目应回收，仍有 %d 个", n)
	}
}

// TestOpContextLifecycleBudget：同步规划的预算在创建时固定为 planTimeout（等待去重锁也在这份预算里，
// 拿锁后不会重新计时），并随服务生命周期取消；门闩已关（服务正在退出）时拒绝开始新的操作。
func TestOpContextLifecycleBudget(t *testing.T) {
	t.Parallel()
	base, cancelBase := context.WithCancel(context.Background())
	var tracked atomic.Int32
	var mu sync.Mutex
	closed := false
	p := New(Deps{BaseCtx: base, Track: func() (func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return nil, context.Canceled
		}
		tracked.Add(1)
		return func() { tracked.Add(-1) }, nil
	}})
	ctx, cancel, err := p.opContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("同步规划应有总预算")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > planTimeout {
		t.Fatalf("预算 %v 应不超过 %v", remaining, planTimeout)
	}
	if tracked.Load() != 1 {
		t.Fatalf("应登记 1 次在途操作，实际 %d", tracked.Load())
	}
	cancelBase()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("规划 context 没有随服务生命周期取消")
	}
	cancel()
	if tracked.Load() != 0 {
		t.Fatalf("规划结束后应释放登记，实际 %d", tracked.Load())
	}
	mu.Lock()
	closed = true
	mu.Unlock()
	if _, _, err := p.opContext(context.Background()); err == nil {
		t.Fatal("门闩关闭后应拒绝开始新的规划")
	}
}

// TestPlanLockWaitSharesBudget：同一去重键的等待锁使用规划自己的预算，服务生命周期取消时立即中断（不会等满 10 分钟）。
func TestPlanLockWaitSharesBudget(t *testing.T) {
	t.Parallel()
	base, cancelBase := context.WithCancel(context.Background())
	p := New(Deps{BaseCtx: base})
	hold, err := p.locks.acquire(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	ctx, cancel, err := p.opContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	// 等待锁用的是规划自己的 deadline：不会在拿锁后重新得到一份完整的 10 分钟。
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > planTimeout {
		t.Fatalf("等待锁应使用同一份预算：deadline=%v ok=%v", deadline, ok)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancelBase()
	}()
	start := time.Now()
	unlock, err := p.locks.acquire(ctx, "k")
	if err == nil {
		unlock()
		t.Fatal("锁被持有时不应拿到锁")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("等待锁 %v 才中断：没有使用同一份预算", waited)
	}
}

// interruptWait 是下面两个测试等待规划结束或被中断的上限：远小于 planTimeout，超过即说明没有用对 context。
const interruptWait = 10 * time.Second

// TestTriggerAuditAfterCallerCancel：手动触发的调用方在规划途中取消（HTTP 客户端断开）时，规划和审计日志用的是服务端
// 预算，不受影响：照常建出请求，并记下 ai_review.trigger。取消发生在规划读取审计说明的 blob 时（这次读取在服务端预算内）。
func TestTriggerAuditAfterCallerCancel(t *testing.T) {
	h := newHarness(t)
	h.enableReview(reviewConfig)
	h.commitOn("main", map[string]string{agentcfg.DefaultReviewInstructions: "审计说明\n"}, "审计说明")
	blob := "/git/blobs/" + h.git("rev-parse", "main:"+agentcfg.DefaultReviewInstructions)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	var hit atomic.Bool
	h.setIntercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, blob) && !hit.Swap(true) {
			cancel()
		}
		return false
	})
	id, _, err := h.rev.Trigger(ctx, &TriggerRequest{Repo: testRepo, Ref: "main", Actor: "bob", Source: store.SourceCLI})
	if !hit.Load() {
		t.Fatal("前提：规划应读取审计说明的 blob")
	}
	if err != nil || id == 0 {
		t.Fatalf("调用方取消后规划应照常完成：id=%d err=%v", id, err)
	}
	if n := h.queryInt(`SELECT count(*) FROM audit_log WHERE action='ai_review.trigger'`); n != 1 {
		t.Fatalf("应记 1 条 ai_review.trigger 审计日志，实际 %d", n)
	}
}

// TestPlanInterruptedByLifecycle：规划用的是随服务生命周期取消的服务端预算：服务关闭时，正在读取 GitHub 的规划立即中断，
// 不建请求（调用方的 context 没有取消）。中断发生在读取 PR base 的 git tree 时（这次读取在服务端预算内）。
func TestPlanInterruptedByLifecycle(t *testing.T) {
	h := newHarness(t)
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	h.rev.baseCtx = base
	cfgBase := h.enableReview(reviewConfig)
	head := h.commitOn(featureRef, map[string]string{"f.go": "package f\n"}, "feature")

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var hit atomic.Bool
	h.setIntercept(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/git/trees/"+cfgBase) || hit.Swap(true) {
			return false
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	done := make(chan error, 1)
	go func() {
		_, err := h.rev.PlanEvent(context.Background(), h.prEvent("opened", head, cfgBase))
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(interruptWait):
		t.Fatal("规划没有读取 base 的 git tree")
	}
	cancelBase()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("服务关闭时规划应中断")
		}
	case <-time.After(interruptWait):
		t.Fatal("服务关闭后规划没有中断：读取 GitHub 没有用服务端预算")
	}
	if n := h.queryInt(`SELECT count(*) FROM ai_requests WHERE repo_id=$1`, testRepoID); n != 0 {
		t.Fatalf("中断的规划不应建请求，实际 %d 个", n)
	}
}
