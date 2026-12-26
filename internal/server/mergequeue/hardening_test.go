package mergequeue

import (
	"net/http"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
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
