package runnerapi

import (
	"testing"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestService_FetchCredentials_missingDoesNotIssue(t *testing.T) {
	t.Parallel()
	g := newGitHarness(t)
	h := g.harness
	h.addJob(h.addRun(g.app), func(j *jobRow) {
		j.spec.Secrets = []string{"MISSING"}
		j.spec.Env = map[string]string{"T": "${{ secrets.MISSING }}"}
	})
	r := h.enrollRunner()
	ref := r.mustAcquire(1, 1)[0].Ref
	before := len(g.tokens())
	_, err := h.client.FetchCredentials(t.Context(), withAuth(r.token, &runnerv1.FetchCredentialsRequest{Ref: ref}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("缺少 secret 时应拒绝：%v", err)
	}
	if n := len(g.tokens()) - before; n != 0 {
		t.Fatalf("缺少 secret 时签发了 %d 枚源码 token", n)
	}
}
