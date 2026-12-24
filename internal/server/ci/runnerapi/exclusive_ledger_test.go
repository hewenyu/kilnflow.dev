package runnerapi

import (
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestService_FetchSecrets_spacedTemplate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	repo := h.addRepo()
	h.setSecret(store.ScopeRepo, repo, "EXAMPLE", "leaked")
	h.addJob(h.addRun(repo), func(j *jobRow) {
		j.spec.Executor = workflow.ExecutorHost
		j.spec.Env = map[string]string{"TEMPLATE": "${{ secrets.EXAMPLE }}"}
		j.spec.Secrets = nil
	})
	r := h.enrollRunner(func(o *runnerOpts) { o.executors = []string{"host"} })
	job := r.mustAcquire(1, 1)[0]
	if len(job.SecretNames) != 0 {
		t.Fatalf("变量文本不应下发 SecretNames：%v", job.SecretNames)
	}
	resp, err := h.client.FetchSecrets(t.Context(), withAuth(r.token, &runnerv1.FetchSecretsRequest{Ref: job.Ref}))
	if err != nil {
		t.Fatalf("FetchSecrets：%v", err)
	}
	if len(resp.Msg.Secrets) != 0 {
		t.Fatalf("FetchSecrets = %v", resp.Msg.Secrets)
	}
}

func TestService_Acquire_exclusiveHostJobLedger(t *testing.T) {
	t.Parallel()
	t.Run("still_referenced", func(t *testing.T) {
		h := newHarness(t)
		r := h.enrollRunner(withPlatforms([]string{"host"}, "darwin/arm64"))
		run := h.addRun(h.addRepo())
		secret := h.addJob(run, func(j *jobRow) {
			j.spec.Executor, j.spec.Platform, j.priority = workflow.ExecutorHost, "darwin/arm64", 3
			j.spec.Secrets = []string{"TOKEN"}
			j.spec.Env = map[string]string{"TOKEN": "${{ secrets.TOKEN }}"}
		})
		first := r.mustAcquire(1, 1)[0]
		if first.JobId != secret || len(first.SecretNames) != 1 {
			t.Fatalf("首次应领到引用 secret 的 job %d，实际 %+v", secret, first)
		}
		h.addJob(run, func(j *jobRow) {
			j.spec.Executor, j.spec.Platform, j.priority = workflow.ExecutorHost, "darwin/arm64", 1
		})
		r.state.RunningJobs = 1
		if jobs := acquireJobs(t, r); len(jobs) != 0 {
			t.Errorf("引用 secret 的 host job 仍在运行时又领到了 %d 个 job", len(jobs))
		}
	})
	t.Run("covered", func(t *testing.T) {
		h := newHarness(t)
		r := h.enrollRunner(withPlatforms([]string{"host"}, "darwin/arm64"))
		run := h.addRun(h.addRepo())
		covered := h.addJob(run, func(j *jobRow) {
			j.spec.Executor, j.spec.Platform, j.priority = workflow.ExecutorHost, "darwin/arm64", 3
			j.spec.Secrets = []string{"TOKEN"}
			j.spec.Env = map[string]string{"TOKEN": "local"}
		})
		first := r.mustAcquire(1, 1)[0]
		if first.JobId != covered || len(first.SecretNames) != 0 {
			t.Fatalf("覆盖后不应再独占，实际 job %d SecretNames %v", first.JobId, first.SecretNames)
		}
		plain := h.addJob(run, func(j *jobRow) {
			j.spec.Executor, j.spec.Platform, j.priority = workflow.ExecutorHost, "darwin/arm64", 1
		})
		r.state.RunningJobs = 1
		jobs := acquireJobs(t, r)
		if len(jobs) != 1 || jobs[0].JobId != plain {
			t.Errorf("引用已被覆盖时后续应领到普通 job %d，实际 %+v", plain, jobs)
		}
	})
}

func acquireJobs(t *testing.T, r *testRunner) []*runnerv1.JobSpec {
	t.Helper()
	resp, err := r.acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	return resp.Jobs
}
