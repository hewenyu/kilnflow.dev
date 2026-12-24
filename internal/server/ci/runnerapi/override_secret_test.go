package runnerapi

import (
	"testing"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestService_FetchSecrets_overriddenUnused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	repo := h.addRepo()
	h.addJob(h.addRun(repo), func(j *jobRow) {
		j.spec.Executor = workflow.ExecutorHost
		j.spec.Env = map[string]string{"TOKEN": "local"}
		j.spec.Secrets = []string{"PROD"}
	})
	r := h.enrollRunner(func(o *runnerOpts) { o.executors = []string{"host"} })
	job := r.mustAcquire(1, 1)[0]
	if len(job.SecretNames) != 0 {
		t.Fatalf("覆盖后仍下发 SecretNames：%v", job.SecretNames)
	}
	resp, err := h.client.FetchSecrets(t.Context(), withAuth(r.token, &runnerv1.FetchSecretsRequest{Ref: job.Ref}))
	if err != nil {
		t.Fatalf("被覆盖的 secret 不应阻止 FetchSecrets：%v", err)
	}
	if len(resp.Msg.Secrets) != 0 {
		t.Fatalf("FetchSecrets = %v", resp.Msg.Secrets)
	}
}

func TestService_FetchSecrets_stepStillReferences(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	repo := h.addRepo()
	h.addJob(h.addRun(repo), func(j *jobRow) {
		j.spec.Executor = workflow.ExecutorHost
		j.spec.Env = map[string]string{"TOKEN": "local"}
		j.spec.Secrets = []string{"PROD"}
		j.spec.Steps = []workflow.StepSpec{{Name: "use", Run: "true", Shell: "sh", Env: map[string]string{"OTHER": "${{ secrets.PROD }}"}}}
	})
	r := h.enrollRunner(func(o *runnerOpts) { o.executors = []string{"host"} })
	ref := r.mustAcquire(1, 1)[0].Ref
	_, err := h.client.FetchSecrets(t.Context(), withAuth(r.token, &runnerv1.FetchSecretsRequest{Ref: ref}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || err == nil {
		t.Fatalf("步骤仍引用的 secret 缺失时应拒绝：%v", err)
	}
}
