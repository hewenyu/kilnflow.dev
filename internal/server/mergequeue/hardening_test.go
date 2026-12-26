package mergequeue

import (
	"net/http"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestCloseIssueNotFoundFailsImmediately(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	notFound := &fakegithub.APIErr{Status: http.StatusNotFound, Message: "Not Found"}
	h.fake.SetIssue(thisRepo, fakegithub.Issue{Number: 3, CloseErr: notFound})
	h.mergeWithIssues(nil, fakegithub.IssueRef{Number: 3})

	h.wantIssues(7, issuesFailed, "已放弃")
	var tries int
	if err := h.db.QueryRow(h.ctx, `SELECT issues_tries FROM merge_queue WHERE repo_id=$1 AND pr_number=7 ORDER BY id DESC LIMIT 1`, repoID).Scan(&tries); err != nil {
		t.Fatal(err)
	}
	if tries != 1 {
		t.Fatalf("404 后 tries = %d，预期 1", tries)
	}
}

func TestResolveIssuesRetryAndDismiss(t *testing.T) {
	t.Parallel()
	t.Run("25h放弃后重试", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.fake.SetIssue(thisRepo, fakegithub.Issue{Number: 5})
		h.mergeWithIssues(func(p *fakegithub.Pull) { p.ClosingIssuesForbidden = true }, fakegithub.IssueRef{Number: 5})

		h.wantIssues(7, issuesPending, "Issues 的读写权限")
		h.exec(`UPDATE merge_queue SET finished_at=now()-interval '25 hours' WHERE pr_number=7`)
		h.process()
		h.wantIssues(7, issuesFailed, "已放弃")

		h.exec(`DELETE FROM outbox WHERE kind=$1`, mqevents.KindMergeQueue)
		repo, err := store.GetRepo(h.ctx, h.db, repoID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.ResolveIssues(h.ctx, repo, 7, false, "alice"); err != nil {
			t.Fatalf("ResolveIssues retry failed: %v", err)
		}
		var tries int
		if err := h.db.QueryRow(h.ctx, `SELECT issues_tries FROM merge_queue WHERE repo_id=$1 AND pr_number=7 ORDER BY id DESC LIMIT 1`, repoID).Scan(&tries); err != nil {
			t.Fatal(err)
		}
		if tries != 0 {
			t.Fatalf("retry 后 tries = %d，预期 0", tries)
		}
		var pending int
		if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND state='pending'`, mqevents.KindMergeQueue).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("已合并的 PR 重试关闭 issue 时应立即通知执行者：pending=%d err=%v", pending, err)
		}
		h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.ClosingIssuesForbidden = false })
		h.process()
		h.wantIssues(7, issuesDone, "#5")
	})

	t.Run("结果不明时重试与标记已处理", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.fake.SetIssue(thisRepo, fakegithub.Issue{Number: 5, CloseErr: &fakegithub.APIErr{Status: http.StatusInternalServerError, Message: "boom"}})
		h.mergeWithIssues(nil, fakegithub.IssueRef{Number: 5})
		h.wantIssues(7, issuesPending, "结果不明")
		h.process()
		h.wantIssues(7, issuesDone, "#5 的结果不明")

		repo, err := store.GetRepo(h.ctx, h.db, repoID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.ResolveIssues(h.ctx, repo, 7, false, "alice"); err != nil {
			t.Fatalf("ResolveIssues retry unknown failed: %v", err)
		}
		var issuePhase string
		if err := h.db.QueryRow(h.ctx, `SELECT issues->>'5' FROM merge_queue WHERE repo_id=$1 AND pr_number=7 ORDER BY id DESC LIMIT 1`, repoID).Scan(&issuePhase); err != nil {
			t.Fatal(err)
		}
		if issuePhase != "closing" {
			t.Fatalf("retry 后 unknown 应转为 closing，实际 %q", issuePhase)
		}
		h.fake.UpdateIssue(thisRepo, 5, func(is *fakegithub.Issue) { is.CloseErr = nil })
		h.process()
		h.wantIssues(7, issuesDone, "#5")

		h.exec(`UPDATE merge_queue SET issues_state=$1, status_code=$2, status_params='{"unknown":[5]}'::jsonb WHERE repo_id=$3 AND pr_number=7`,
			issuesDone, StatusIssuesDone, repoID)
		if err := h.svc.ResolveIssues(h.ctx, repo, 7, true, "alice"); err != nil {
			t.Fatalf("ResolveIssues dismiss failed: %v", err)
		}
		var audits int
		if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='mergequeue.issues_dismissed'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 1 {
			t.Fatalf("dismiss 审计条数 = %d，预期 1", audits)
		}
		var unknownLen int
		if err := h.db.QueryRow(h.ctx, `SELECT jsonb_array_length(coalesce(status_params->'unknown','[]'::jsonb)) FROM merge_queue WHERE repo_id=$1 AND pr_number=7 ORDER BY id DESC LIMIT 1`, repoID).Scan(&unknownLen); err != nil {
			t.Fatal(err)
		}
		if unknownLen != 0 {
			t.Fatalf("dismiss 后 unknown 数量 = %d，预期 0", unknownLen)
		}
	})
}
