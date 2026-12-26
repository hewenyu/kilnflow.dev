package ai

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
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
	h.waitForLocks(ctx, 2)
	if err := tx.Commit(ctx); err != nil {
		h.t.Fatal(err)
	}
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.run == nil || b.run == nil || a.run.ID != b.run.ID {
		h.t.Fatalf("并发重放应返回同一个 run：%+v (%v)，%+v (%v)", a.run, a.err, b.run, b.err)
	}
	return a.run.ID
}

func (h *harness) waitForLocks(ctx context.Context, want int) {
	h.t.Helper()
	for {
		var blocked int
		if err := h.db.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND state='active'`).Scan(&blocked); err != nil {
			h.t.Fatal(err)
		}
		if blocked == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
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

func TestRerunAfterConcurrentPurge(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	orig := h.completeReview(ev)
	h.now = h.now.Add(13 * time.Hour)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tx, err := h.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockXact(ctx, tx, groupLockKey(orig.RepoID, orig.GroupKey)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.Rerun(ctx, RerunRequest{RunID: orig.ID, Actor: "alice"})
		done <- err
	}()
	h.waitForLocks(ctx, 1)
	if purged, err := h.svc.Purge(ctx, h.now.Add(-12*time.Hour)); err != nil || purged["ai_review_runs"] != 1 {
		t.Fatalf("清理审计记录：%v err=%v", purged, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("重跑等待分组锁期间说明已被清理，不应再创建任务：%v", err)
	}
	if runs, err := h.svc.ListRuns(ctx, ListFilter{RepoID: orig.RepoID}); err != nil || len(runs) != 1 || runs[0].Instructions != "" {
		t.Fatalf("不能恢复已清理的审计说明：%+v err=%v", runs, err)
	}
}

func TestReplanKeepsActiveRerun(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	ctx := t.Context()
	orig := h.planReady(ev)
	if _, err := h.svc.CancelRun(ctx, orig.ID, "alice", "停止"); err != nil {
		t.Fatal(err)
	}
	retry, err := h.svc.Rerun(ctx, RerunRequest{RunID: orig.ID, Actor: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(ctx, AcquireRequest{Provider: orig.Provider})
	if err != nil || acq.Run == nil || acq.Run.ID != retry.ID {
		t.Fatalf("应领取重跑记录：%+v err=%v", acq, err)
	}
	replay, err := h.svc.PlanPullRequest(ctx, ev)
	if err != nil || replay == nil || replay.ID != retry.ID || replay.State != StateRunning {
		t.Fatalf("相同 PR 事件应沿用正在重跑的审计 %d：%+v err=%v", retry.ID, replay, err)
	}
	if _, err := h.svc.SubmitResult(ctx, SubmitRequest{
		RunID: retry.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	}); err != nil {
		t.Fatalf("原领取者仍应能提交报告：%v", err)
	}
}

func (h *harness) completeReview(ev PullRequestEvent) *Run {
	h.t.Helper()
	ctx := h.t.Context()
	first := h.planReady(ev)
	acq, err := h.svc.AcquireNext(ctx, AcquireRequest{Provider: first.Provider})
	if err != nil || acq.Run == nil {
		h.t.Fatalf("领取失败：%+v err=%v", acq, err)
	}
	result, err := h.svc.SubmitResult(ctx, SubmitRequest{
		RunID: first.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return result.Run
}

func TestReplanChangedRepositories(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fromSelf bool
	}{{"同一提交", false}, {"合并队列更新分支", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, ev := newParallelReview(t)
			first := h.completeReview(ev)
			const config = ".kiln/agent/config.yml"
			ev.BaseSHA = h.git.commit(map[string]string{
				config: h.git.run("show", ev.BaseSHA+":"+config) + "\n  allowed_repositories: [alice/demo, alice/lib]\n",
			}, "只调整审计所需仓库")
			if tc.fromSelf {
				ev.HeadSHA = h.git.commit(map[string]string{"file": "2"}, "更新分支")
				ev.FromSelf = true
				h.svc.updatedFrom = func(context.Context, store.Querier, int64, int, string, string) (string, error) {
					return first.HeadSHA, nil
				}
			}
			current := h.planReady(ev)
			if current.ID == first.ID || current.RulesCommit != ev.BaseSHA || !slices.Equal(current.AllowedRepos, []string{"alice/demo", "alice/lib"}) {
				t.Fatalf("仓库范围变化后应重新规划：%+v", current)
			}
			if replay := h.planReady(ev); replay.ID != current.ID {
				t.Fatalf("仓库范围未变化时应复用 %d，实际为 %d", current.ID, replay.ID)
			}
		})
	}
}

func TestReplanRestoredRules(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	ctx := t.Context()
	first := h.completeReview(ev)
	ev.BaseSHA = h.git.commit(map[string]string{".kiln/agent/review.md": "新规则"}, "修改规则")
	obsolete := h.planReady(ev)
	ev.BaseSHA = h.git.commit(map[string]string{".kiln/agent/review.md": "规则"}, "还原规则")
	current := h.planReady(ev)
	if current.RulesCommit != ev.BaseSHA || current.RulesDigest != first.RulesDigest || current.ID == first.ID {
		t.Fatalf("还原规则后应重新规划：%+v", current)
	}
	if run, err := h.svc.GetRun(ctx, obsolete.ID); err != nil || run.State != StateCancelled {
		t.Fatalf("中间规则的审计应取消：%+v err=%v", run, err)
	}
	got, err := h.svc.PRVerifications(ctx, h.db, ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef, false)
	if err != nil || len(got) != 1 || got[0].ID != current.ID || got[0].State != string(store.RunQueued) {
		t.Fatalf("合并门禁应与最新规划一致：%+v err=%v", got, err)
	}
	if repeat := h.planReady(ev); repeat.ID != current.ID {
		t.Fatalf("重复规划应复用本次审计 %d，实际为 %d", current.ID, repeat.ID)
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
