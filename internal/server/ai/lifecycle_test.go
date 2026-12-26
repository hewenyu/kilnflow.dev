package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func newParallelReview(t *testing.T) (*harness, PullRequestEvent) {
	t.Helper()
	h, base := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  max_concurrency: 2\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	return h, PullRequestEvent{
		Repo: h.repo, PRNumber: 7, HeadRef: "f", HeadSHA: base, BaseRef: "main", BaseSHA: base, Sender: "alice", Source: "webhook",
	}
}

func (h *harness) planReady(ev PullRequestEvent) *Run {
	h.t.Helper()
	r, err := h.svc.PlanPullRequest(h.t.Context(), ev)
	if err != nil || r == nil || r.State != StateReady {
		h.t.Fatalf("规划结果应为 ready：%+v err=%v", r, err)
	}
	return r
}

func (h *harness) concurrentReplay(lock func(context.Context, pgx.Tx) error, call func(context.Context) (*Run, error)) int64 {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 30*time.Second)
	defer cancel()
	tx, err := h.db.Begin(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lock(ctx, tx); err != nil {
		h.t.Fatal(err)
	}
	type result struct {
		run *Run
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			run, err := call(ctx)
			results <- result{run, err}
		}()
	}
	for {
		var blocked int
		if err := h.db.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND state='active'`).Scan(&blocked); err != nil {
			h.t.Fatal(err)
		}
		if blocked == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		h.t.Fatal(err)
	}
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.run == nil || b.run == nil || a.run.ID != b.run.ID {
		h.t.Fatalf("并发重放应返回同一个 run：%+v (%v)，%+v (%v)", a.run, a.err, b.run, b.err)
	}
	return a.run.ID
}

func TestConcurrentAcquireReplay(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	first := h.planReady(ev)
	ev.PRNumber++
	second := h.planReady(ev)
	id := h.concurrentReplay(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SELECT id FROM repos WHERE id=$1 FOR UPDATE", h.repo.ID)
		return err
	}, func(ctx context.Context) (*Run, error) {
		res, err := h.svc.AcquireNext(ctx, AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "same-request"})
		if err != nil {
			return nil, err
		}
		return res.Run, nil
	})
	pending, err := h.svc.GetRun(t.Context(), second.ID)
	if err != nil || id != first.ID || pending.State != StateReady || pending.AttemptCount != 0 {
		t.Fatalf("同一请求只能领取最早的一个任务：id=%d，第二个任务 %+v err=%v", id, pending, err)
	}
}

func TestConcurrentRerunReplay(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	orig := h.planReady(ev)
	if _, err := h.svc.CancelRun(t.Context(), orig.ID, "alice", "停止"); err != nil {
		t.Fatal(err)
	}
	id := h.concurrentReplay(func(ctx context.Context, tx pgx.Tx) error {
		return store.LockXact(ctx, tx, groupLockKey(orig.RepoID, orig.GroupKey))
	}, func(ctx context.Context) (*Run, error) {
		return h.svc.Rerun(ctx, RerunRequest{RunID: orig.ID, DeliveryID: "retry", Actor: "alice"})
	})
	r, err := h.svc.GetRun(t.Context(), id)
	if err != nil || r.State != StateReady || r.ID == orig.ID {
		t.Fatalf("重复投递不能取消第一次重跑：%+v err=%v", r, err)
	}
}

func TestRerunRejectsOldBase(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	orig := h.planReady(ev)
	h.git.run("branch", "dev", ev.BaseSHA)
	ev.BaseRef = "dev"
	current := h.planReady(ev)
	if _, err := h.svc.Rerun(t.Context(), RerunRequest{RunID: orig.ID, Actor: "alice"}); !errors.Is(err, ErrInvalidStat) {
		t.Errorf("PR 改投 dev 后不应重跑 main 的检查：%v", err)
	}
	if r, err := h.svc.GetRun(t.Context(), current.ID); err != nil || r.State != StateReady {
		t.Fatalf("dev 的检查应保持 ready：%+v err=%v", r, err)
	}
}

func TestSubmitFailureReplay(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	run := h.planReady(ev)
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud"})
	if err != nil {
		t.Fatal(err)
	}
	req := SubmitRequest{RunID: run.ID, Epoch: acq.Run.Epoch, Outcome: "failed", Reason: "工具失败"}
	for _, replay := range []bool{false, true} {
		if res, err := h.svc.SubmitResult(t.Context(), req); err != nil || res.Replayed != replay {
			t.Fatalf("同一失败结果重试应幂等：%+v err=%v", res, err)
		}
	}
	req.Reason = "其他失败"
	if _, err := h.svc.SubmitResult(t.Context(), req); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("失败原因不同不应视为重放：%v", err)
	}
}

func TestPRReviewOutboxReadError(t *testing.T) {
	t.Parallel()
	h, _ := newParallelReview(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.svc.HandlePRReviewOutbox(ctx, []byte(`{"run_id":1}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("读取失败应返回原错误：%v", err)
	}
}

func TestSweepReachesWaitingReviewsBeyondFirstBatch(t *testing.T) {
	t.Parallel()
	h, _ := newParallelReview(t)
	const lastPR = sweepBatch + 1
	if _, err := h.db.Exec(t.Context(), `INSERT INTO ai_review_runs
		(repo_id, repo_name, pr_number, head_sha, trigger_mode, state)
		SELECT $1, $2, n, 'head', 'after_full_ci', 'waiting_ci' FROM generate_series(1, $3::int) n`,
		h.repo.ID, h.repo.FullName(), lastPR); err != nil {
		t.Fatal(err)
	}
	h.svc.prPlanned = func(_ context.Context, _ store.Querier, _ int64, pr int, _, _ string) (bool, error) {
		return pr == lastPR, nil
	}
	for range 2 {
		if err := h.svc.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var ready []int
	if err := h.db.QueryRow(t.Context(), `SELECT array_agg(pr_number) FROM ai_review_runs WHERE state='ready'`).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0] != lastPR {
		t.Fatalf("前一批长时间等待时，后面的 PR 也应被检查：ready=%v", ready)
	}
}

func TestFullCIFailurePrecedesWaiting(t *testing.T) {
	t.Parallel()
	for _, state := range []store.RunState{store.RunFailed, store.RunCancelled} {
		verifs := []store.Verification{{State: string(store.RunActive)}, {State: string(state)}}
		if got := evaluateFullCI(verifs); got != ciGateFailed {
			t.Errorf("已有 %s 时不应继续等待其他 workflow：%v", state, got)
		}
	}
}
