package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestRenderReviewBodyPreservesMarkerWhenTruncated(t *testing.T) {
	t.Parallel()
	run := &Run{ID: 42}
	rep := &aireport.Report{
		Version: 2,
		Verdict: aireport.VerdictIssuesFound,
		Summary: strings.Repeat("问题摘要内容。", 12000),
	}
	body, _ := renderReviewBody(run, rep)
	if len(body) > maxReviewBodyBytes {
		t.Fatalf("body 超过上限：%d > %d", len(body), maxReviewBodyBytes)
	}
	marker := reviewMarker(run.ID)
	if !strings.Contains(body, marker) {
		t.Fatalf("截断后的 body 丢失幂等标记 %q", marker)
	}
}

func TestSubmitResultSetsStartedAtAndGetStatusCancelledAfterReclaim(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 101, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "k-1"})
	if err != nil || acq.Action != "start_new" {
		t.Fatalf("AcquireNext failed: acq=%+v err=%v", acq, err)
	}
	if acq.Run.StartedAt != nil {
		t.Fatalf("C22: 领取时 started_at 应为空")
	}
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET state='ready' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	st, err := h.svc.GetStatus(t.Context(), run.ID, acq.Run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Cancelled {
		t.Fatalf("run 回到 ready 后旧 epoch 的 GetStatus 应返回 Cancelled=true：%+v", st)
	}
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET state='running' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	raw := sampleReportJSON(aireport.VerdictNoIssues)
	res, err := h.svc.SubmitResult(t.Context(), SubmitRequest{
		RunID: run.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.StartedAt == nil {
		t.Fatalf("跳过 BindSession 直接 SubmitResult 应补写 run.started_at")
	}
	var attStarted bool
	if err := h.db.QueryRow(t.Context(), `SELECT started_at IS NOT NULL FROM ai_review_attempts WHERE id=$1`, acq.Attempt.ID).Scan(&attStarted); err != nil {
		t.Fatal(err)
	}
	if !attStarted {
		t.Fatalf("跳过 BindSession 直接 SubmitResult 应补写 attempt.started_at")
	}
}

func TestReplayAcquireChecksProviderAndRepoFilter(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	if _, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 102, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "dup-key"})
	if err != nil || acq.Action != "start_new" {
		t.Fatalf("首次领取失败: acq=%+v err=%v", acq, err)
	}
	otherProv, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "other-provider", IdempotencyKey: "dup-key"})
	if err != nil || otherProv.Action != "idle" {
		t.Fatalf("不同 provider 不应复用其他任务的 idempotency_key: %+v err=%v", otherProv, err)
	}
	otherRepo, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", RepoFilter: "acme/other", IdempotencyKey: "dup-key"})
	if err != nil || otherRepo.Action != "idle" {
		t.Fatalf("不同 repoFilter 不应复用其他仓库的任务: %+v err=%v", otherRepo, err)
	}
	same, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", RepoFilter: h.repo.FullName(), IdempotencyKey: "dup-key"})
	if err != nil || same.Action != "resume" || same.Run.ID != acq.Run.ID {
		t.Fatalf("同作用域重放应 resume 原任务: %+v err=%v", same, err)
	}
}

func TestStuckPublishingTransitionsToUnknown(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 103, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	rep := string(sampleReportJSON(aireport.VerdictNoIssues))
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET state='succeeded', report=$2::jsonb, review_state='publishing' WHERE id=$1`, run.ID, rep); err != nil {
		t.Fatal(err)
	}
	payload := []byte(fmt.Sprintf(`{"run_id":%d}`, run.ID))
	if err := h.svc.HandlePRReviewOutbox(t.Context(), payload); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := h.svc.GetRun(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReviewState != ReviewUnknown {
		t.Fatalf("publishing 崩溃且 GitHub 无标记时应转为 unknown，实际 %s", got.ReviewState)
	}
}

func TestEvaluateFastCheckMissingWorkflowFailsClosed(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: after_fast_ci\n    fast_checks: [ci-typo/test]\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	h.ci = []store.Verification{{Source: "ci", State: string(store.RunSucceeded)}}
	gate, err := h.svc.evaluateCIGate(context.Background(), h.db, h.repo.ID, 1, baseSHA, "main", "after_fast_ci", []string{"ci-typo/test"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if gate != ciGateFailed {
		t.Fatalf("fast_checks 指向不存在的 workflow 应 fail-closed 返回 ciGateFailed，实际 %v", gate)
	}
}

func TestCarryOverUnpublishedDoesNotFabricatePublished(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	h.git.run("checkout", "-q", "-b", "feature")
	head1 := h.git.commit(map[string]string{"a.txt": "1"}, "c1")
	head2 := h.git.commit(map[string]string{"a.txt": "2"}, "c2")
	h.svc.updatedFrom = func(_ context.Context, _ store.Querier, _ int64, pr int, head, baseRef string) (string, error) {
		if pr == 31 && head == head2 && baseRef == "main" {
			return head1, nil
		}
		return "", nil
	}
	r1, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 31, HeadRef: "feature", HeadSHA: head1, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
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
	r2, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 31, HeadRef: "feature", HeadSHA: head2, BaseRef: "main", BaseSHA: baseSHA, Sender: "kiln[bot]", Source: "webhook", FromSelf: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r2.State != StateSucceeded || r2.ReviewState != ReviewPending || r2.ReviewURL != "" {
		t.Fatalf("未发布且无 review_url 的前序审计不应被伪造为 published：%+v", r2)
	}
}

func TestReconcileReviewRecheckAndRepublish(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	rep := string(sampleReportJSON(aireport.VerdictNoIssues))

	r1, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 104, HeadRef: "f1", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET state='succeeded', report=$2::jsonb, review_state='unknown' WHERE id=$1`, r1.ID, rep); err != nil {
		t.Fatal(err)
	}
	h.fake.AddReview(h.repo.FullName(), 104, fakegithub.Review{
		Body: reviewMarker(r1.ID),
		User: &fakegithub.ReviewUser{ID: 1, Login: "kiln[bot]", Type: "Bot"},
	})
	got, err := h.svc.ReconcileReview(t.Context(), r1.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReviewState != ReviewPublished || got.ReviewURL == "" {
		t.Fatalf("GitHub 已有 bot 标记时应回填 published 与 URL：%+v", got)
	}

	r2, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 105, HeadRef: "f2", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `UPDATE ai_review_runs SET state='succeeded', report=$2::jsonb, review_state='unknown' WHERE id=$1`, r2.ID, rep); err != nil {
		t.Fatal(err)
	}
	still, err := h.svc.ReconcileReview(t.Context(), r2.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if still.ReviewState != ReviewUnknown {
		t.Fatalf("无标记且 republish=false 时应保持 unknown，实际 %s", still.ReviewState)
	}
	requeued, err := h.svc.ReconcileReview(t.Context(), r2.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if requeued.ReviewState != ReviewPending {
		t.Fatalf("无标记且 republish=true 时应回到 pending，实际 %s", requeued.ReviewState)
	}
	var outboxCount int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE dedupe_key=$1 AND state='pending'`, fmt.Sprintf("ai-pr-review:%d", r2.ID)).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if outboxCount != 1 {
		t.Fatalf("republish 后应有 1 条 pending outbox，实际 %d", outboxCount)
	}
}

func TestListRunsBeforeID(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	ids := make([]int64, 3)
	for i := range ids {
		r, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
			Repo: h.repo, PRNumber: 200 + i, HeadRef: fmt.Sprintf("b%d", i), HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = r.ID
	}
	page1, err := h.svc.ListRuns(t.Context(), ListFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 || page1[0].ID != ids[2] || page1[1].ID != ids[1] {
		t.Fatalf("第一页应返回最新 2 条 %v，实际 %+v", ids[1:], page1)
	}
	page2, err := h.svc.ListRuns(t.Context(), ListFilter{BeforeID: page1[1].ID, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 || page2[0].ID != ids[0] {
		t.Fatalf("第二页应返回最旧 1 条 %d，实际 %+v", ids[0], page2)
	}
}
