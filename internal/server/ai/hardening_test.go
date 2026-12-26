package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestPRVerificationsIsolatesBaseRefAndCancelledReplan(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 15, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	if other, err := h.svc.PRVerifications(t.Context(), h.db, h.repo.ID, 15, baseSHA, "dev", false); err != nil || len(other) != 0 {
		t.Fatalf("不同目标分支不应命中验证：%+v err=%v", other, err)
	}
	if _, err := h.svc.CancelRun(t.Context(), run.ID, "alice", "closed"); err != nil {
		t.Fatal(err)
	}
	reopened, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 15, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.ID == run.ID || reopened.State != StateReady {
		t.Fatalf("已取消 run 后重开 PR 必须创建新的 ready run：old=%d new=%+v", run.ID, reopened)
	}
	draftRes, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 15, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook", Draft: true,
	})
	if err != nil || draftRes != nil {
		t.Fatalf("草稿 PR 不应规划审计：run=%+v err=%v", draftRes, err)
	}
	got, _ := h.svc.GetRun(t.Context(), reopened.ID)
	if got.State != StateCancelled {
		t.Fatalf("转为草稿后应取消进行中的审计：%s", got.State)
	}
}

func TestAfterFastCIMatrixAndTimedOutAndZeroCI(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: after_fast_ci\n    fast_checks: [ci/test]\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	h.ci = []store.Verification{{
		Source: "ci",
		State:  string(store.RunActive),
		Jobs: []store.VerificationJob{
			{Name: "test", State: string(store.JobSucceeded)},
			{Name: "test", State: string(store.JobRunning)},
		},
	}}
	gate, err := h.svc.evaluateCIGate(t.Context(), h.db, h.repo.ID, 1, baseSHA, "main", "after_fast_ci", []string{"ci/test"}, true)
	if err != nil || gate != ciGateWaiting {
		t.Fatalf("矩阵存在运行中变体时应继续等待：gate=%v err=%v", gate, err)
	}
	h.ci[0].Jobs[1].State = string(store.JobTimedOut)
	gate, err = h.svc.evaluateCIGate(t.Context(), h.db, h.repo.ID, 1, baseSHA, "main", "after_fast_ci", []string{"ci/test"}, true)
	if err != nil || gate != ciGateFailed {
		t.Fatalf("矩阵变体 timed_out 应判定失败而非死等：gate=%v err=%v", gate, err)
	}
	h.ci[0].Jobs[1].State = string(store.JobSkipped)
	gate, err = h.svc.evaluateCIGate(t.Context(), h.db, h.repo.ID, 1, baseSHA, "main", "after_fast_ci", []string{"ci/test"}, true)
	if err != nil || gate != ciGateFailed {
		t.Fatalf("矩阵变体 skipped 应判定失败而非死等：gate=%v err=%v", gate, err)
	}
	h.ci = nil
	gate, err = h.svc.evaluateCIGate(t.Context(), h.db, h.repo.ID, 1, baseSHA, "main", "after_fast_ci", []string{"ci/test"}, true)
	if err != nil || gate != ciGateReady {
		t.Fatalf("CI 已规划完成且无匹配 workflow 时应放行：gate=%v err=%v", gate, err)
	}
}

func TestC22StartedAtOnBindAndSessionURLValidationAndScrubPaths(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 22, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "k22"})
	if err != nil || acq.Action != "start_new" {
		t.Fatalf("acquire failed: %+v err=%v", acq, err)
	}
	if acq.Run.StartedAt != nil {
		t.Fatalf("C22: AcquireNext 不应提前设置 started_at，实际 %v", acq.Run.StartedAt)
	}
	if _, err := h.svc.BindSession(t.Context(), BindRequest{RunID: run.ID, Epoch: acq.Run.Epoch, SessionID: "s1", SessionURL: "javascript:alert(1)"}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("非法 session_url 必须拒绝：%v", err)
	}
	if _, err := h.svc.BindSession(t.Context(), BindRequest{RunID: run.ID, Epoch: acq.Run.Epoch, SessionID: "s1", SessionURL: "https://codex.example.com/s1"}); err != nil {
		t.Fatal(err)
	}
	bound, _ := h.svc.GetRun(t.Context(), run.ID)
	if bound.StartedAt == nil {
		t.Fatal("BindSession 后必须设置 started_at")
	}
	rawRep := []byte(`{"verdict":"no_issues","summary":"检查 /Users/alice/repo/main.go 完毕","scope":"all","findings":[],"checks":[],"unverified":[],"env_notes":[],"preexisting":[],"commands_run":[]}`)
	sub, err := h.svc.SubmitResult(t.Context(), SubmitRequest{RunID: run.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: rawRep})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sub.Run.ReportJSON), "/Users/alice") {
		t.Fatalf("报告中不应残留本机绝对路径：%s", sub.Run.ReportJSON)
	}
}

func TestCarryOverFromMergeQueueUpdatedBranch(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	h.git.run("checkout", "-q", "-b", "feature")
	head1 := h.git.commit(map[string]string{"a.txt": "1"}, "c1")
	head2 := h.git.commit(map[string]string{"a.txt": "2"}, "c2")
	h.svc.updatedFrom = func(_ context.Context, _ store.Querier, _ int64, pr int, head, baseRef string) (string, error) {
		if pr == 30 && head == head2 && baseRef == "main" {
			return head1, nil
		}
		return "", nil
	}
	r1, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 30, HeadRef: "feature", HeadSHA: head1, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud"})
	if err != nil || acq.Run.ID != r1.ID {
		t.Fatalf("acquire failed: %+v err=%v", acq, err)
	}
	if _, err := h.svc.SubmitResult(t.Context(), SubmitRequest{RunID: r1.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues)}); err != nil {
		t.Fatal(err)
	}
	const prevURL = "https://github.com/alice/demo/pull/30#pullrequestreview-1"
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET review_state='published', review_url=$2 WHERE id=$1`, r1.ID, prevURL); err != nil {
		t.Fatal(err)
	}
	readyBefore := len(h.driver.ready)
	r2, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 30, HeadRef: "feature", HeadSHA: head2, BaseRef: "main", BaseSHA: baseSHA, Sender: "kiln[bot]", Source: "webhook", FromSelf: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r2.State != StateSucceeded || r2.ReviewState != ReviewPublished || r2.ReviewURL != prevURL {
		t.Fatalf("合并队列更新应直接沿用已通过且已发布的 AI 审计：%+v", r2)
	}
	if len(h.driver.ready) != readyBefore {
		t.Fatal("沿用结果不应重复唤醒云端驱动")
	}
}

func TestC19PublishReviewAmbiguousBecomesUnknownAndRerunStaleRejected(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	fRepo := &fakegithub.Repo{ID: 42, Owner: "alice", Name: "demo", DefaultBranch: "main", Private: true, Dir: h.git.dir}
	h.fake.SetPull(fRepo, fakegithub.Pull{Number: 41, State: "open", HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main"})
	h.fake.SetFault("POST /repos/alice/demo/pulls/41/reviews", fakegithub.Fault{Lost: true, Times: 1})
	r1, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 41, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.SubmitResult(t.Context(), SubmitRequest{RunID: r1.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues)}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(prReviewPayload{RunID: r1.ID})
	if err := h.svc.HandlePRReviewOutbox(t.Context(), payload); err != nil {
		t.Fatalf("C19 结果不明应记录 unknown 且不再报错重试：%v", err)
	}
	if err := h.svc.HandlePRReviewOutbox(t.Context(), payload); err != nil {
		t.Fatal(err)
	}
	after, _ := h.svc.GetRun(t.Context(), r1.ID)
	revs := h.fake.Reviews("alice/demo", 41)
	if after.ReviewState != ReviewUnknown || len(revs) != 1 {
		t.Fatalf("C19 最多尝试一次：state=%s reviews=%d", after.ReviewState, len(revs))
	}
	h.git.run("checkout", "-q", "-b", "f2")
	head2 := h.git.commit(map[string]string{"b.txt": "x"}, "new head")
	if _, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 41, HeadRef: "f2", HeadSHA: head2, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Rerun(t.Context(), RerunRequest{RunID: r1.ID, Actor: "alice"}); !errors.Is(err, ErrInvalidStat) {
		t.Fatalf("PR 已有新提交时应拒绝重跑旧提交：%v", err)
	}
	h.now = h.now.Add(1 * time.Minute)
}
