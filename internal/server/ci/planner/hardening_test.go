package planner

import (
	"strings"
	"testing"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
)

func TestPlanWorkflowsRejectsTruncatedTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := "0123456789abcdef0123456789abcdef01234567"
	_, err := e.p.planWorkflows(e.ctx, e.client.Inst(e.repo.InstallationID), &Request{Repo: e.repo, SHA: sha}, &gh.Tree{Truncated: true})
	if err == nil || !strings.Contains(err.Error(), "单次返回上限") {
		t.Fatalf("截断的 git tree 应显式报错，实际 %v", err)
	}
}
