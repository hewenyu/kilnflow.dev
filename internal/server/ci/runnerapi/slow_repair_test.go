package runnerapi

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestService_Acquire_slowRepairStillClaimsReadyJob(t *testing.T) {
	var calls atomic.Int32
	h := newHarness(t, func(o *harnessOpts) {
		o.repairOpen = func(ctx context.Context) error {
			calls.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}
	})
	h.pendingJob(func(j *jobRow) {
		j.priority = 5
		j.spec.Secrets = []string{"PROD"}
		j.spec.Env = map[string]string{"TOKEN": "${{ secrets.PROD }}"}
	})
	ready := h.pendingJob()
	r := h.enrollRunner()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := h.client.Acquire(ctx, withAuth(r.token, &runnerv1.AcquireRequest{
		State: r.state, MaxJobs: 1, RequestId: "slow-repair",
	}))
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("没有尝试重新收集旧任务")
	}
	if len(resp.Msg.Jobs) != 1 || resp.Msg.Jobs[0].JobId != ready {
		t.Fatalf("领到 %+v，期望就绪任务 %d", resp.Msg.Jobs, ready)
	}
}
