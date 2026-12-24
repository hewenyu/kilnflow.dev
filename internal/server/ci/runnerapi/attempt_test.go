package runnerapi

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	testManagedPool     = "cloud"
	testManagedPlatform = "linux/amd64"
)

// onePool 是只有一个托管池的来源。
type onePool struct{}

func (onePool) Pools(context.Context) ([]scheduler.ManagedPool, error) {
	return []scheduler.ManagedPool{{
		Key: testManagedPool, Name: testManagedPool, Pool: testManagedPool, Platforms: []string{testManagedPlatform},
		Executors: []string{string(workflow.ExecutorOCI)}, PerJob: store.Resources{CPU: 2, Memory: 8 << 30}, MaxConcurrent: 4,
		State: scheduler.PoolReady,
	}}, nil
}

func withManagedPool(o *harnessOpts) { o.managed = onePool{} }

// managedAttempt 是一次已经提交到平台的托管 attempt 和它的 token。
type managedAttempt struct {
	h     *harness
	job   int64
	ref   *runnerv1.AttemptRef
	token string
}

// submitManaged 创建一个 job，预留到托管池并写下提交意图（phase=submitting），返回它的 attempt 和 token。
func (h *harness) submitManaged() *managedAttempt {
	h.t.Helper()
	ctx := h.t.Context()
	id := h.pendingJob(onPlatform(workflow.ExecutorOCI, testManagedPlatform))
	res, err := scheduler.Reserve(ctx, h.sched, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testManagedPool, Max: 1}}, nil, h.svc.CheckSpec)
	if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != id {
		h.t.Fatalf("托管预留：%+v，err=%v", res, err)
	}
	c := res.Claims[0]
	token, hash := cistore.NewAttemptToken(c.AttemptID)
	if err := h.db.Tx(ctx, func(tx pgx.Tx) error {
		return h.eng.MarkSubmitting(ctx, tx, id, c.AttemptID, c.Epoch, hash, "kiln-test")
	}); err != nil {
		h.t.Fatalf("写下提交意图：%v", err)
	}
	return &managedAttempt{h: h, job: id, ref: &runnerv1.AttemptRef{AttemptId: c.AttemptID, Epoch: c.Epoch}, token: token}
}

func (a *managedAttempt) startResp(platform string) (*runnerv1.StartAttemptResponse, error) {
	resp, err := a.h.client.StartAttempt(a.h.t.Context(), withAuth(a.token, &runnerv1.StartAttemptRequest{Version: "test", Platform: platform}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (a *managedAttempt) start(platform string) (*runnerv1.JobSpec, error) {
	resp, err := a.startResp(platform)
	if err != nil {
		return nil, err
	}
	return resp.Job, nil
}

func (a *managedAttempt) phase() cistore.Phase {
	a.h.t.Helper()
	exec, err := cistore.GetAttemptExec(a.h.t.Context(), a.h.db, &a.ref.AttemptId)
	if err != nil {
		a.h.t.Fatal(err)
	}
	return exec.Phase
}

// TestStartAttempt：一次性 Runner 用 attempt token 取到这次 attempt 的 JobSpec，执行从这时开始；重复调用得到同一份；
// 之后用同一个 token 心跳（不建立本地租约）、写日志、交回结果。
func TestStartAttempt(t *testing.T) {
	h := newHarness(t, withManagedPool)
	a := h.submitManaged()
	ctx := t.Context()

	spec, err := a.start(testManagedPlatform)
	if err != nil {
		t.Fatalf("StartAttempt：%v", err)
	}
	if spec.GetRef().GetAttemptId() != a.ref.AttemptId || spec.GetRef().GetEpoch() != a.ref.Epoch || spec.JobId != a.job || len(spec.Steps) != 1 {
		t.Fatalf("JobSpec = %+v", spec)
	}
	if a.phase() != cistore.PhaseRunning {
		t.Fatalf("phase = %s", a.phase())
	}
	var started bool
	if err := h.db.QueryRow(ctx, `SELECT j.started_at IS NOT NULL AND a.exec_started_at IS NOT NULL FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
		WHERE j.id=$1`, a.job).Scan(&started); err != nil || !started {
		t.Fatalf("没有记录执行开始：%v，err=%v", started, err)
	}
	again, err := a.start(testManagedPlatform)
	if err != nil || again.GetRef().GetAttemptId() != a.ref.AttemptId {
		t.Fatalf("重复的 StartAttempt：%+v，err=%v", again.GetRef(), err)
	}

	h.exec(`UPDATE jobs SET cancel_requested=true WHERE id=$1`, a.job)
	hb, err := h.client.Heartbeat(ctx, withAuth(a.token, &runnerv1.HeartbeatRequest{Ref: a.ref, CurrentStep: 0}))
	if err != nil || !hb.Msg.CancelRequested {
		t.Fatalf("Heartbeat：%+v，err=%v", hb, err)
	}
	if s := h.job(a.job); s.Lease != nil {
		t.Fatalf("托管 attempt 的心跳建立了本地租约：%v", s.Lease)
	}
	if _, err := h.client.AppendLog(ctx, withAuth(a.token, &runnerv1.AppendLogRequest{Ref: a.ref, Data: []byte("hello\n")})); err != nil {
		t.Fatalf("AppendLog：%v", err)
	}
	h.exec(`UPDATE jobs SET cancel_requested=false WHERE id=$1`, a.job)
	if _, err := h.client.Complete(ctx, withAuth(a.token, &runnerv1.CompleteRequest{Ref: a.ref, Outcome: runnerv1.Outcome_OUTCOME_FAILED, ExitCode: 1})); err != nil {
		t.Fatalf("Complete：%v", err)
	}
	if s := h.job(a.job); s.State != store.JobFailed {
		t.Fatalf("job = %+v", s)
	}
	// 交回结果之后 token 作废：它还留在平台的执行记录里，不能再往这次 attempt 的日志里写，也不能调别的接口
	if _, err := h.client.AppendLog(ctx, withAuth(a.token, &runnerv1.AppendLogRequest{Ref: a.ref, Offset: 6, Data: []byte("late\n")})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("结束之后的 AppendLog：err = %v，期望 Unauthenticated", err)
	}
	if _, err := h.client.Heartbeat(ctx, withAuth(a.token, &runnerv1.HeartbeatRequest{Ref: a.ref})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("结束之后的 Heartbeat：err = %v，期望 Unauthenticated", err)
	}
}

// TestStartAttemptFromUnknown：提交结果不明时一次性 Runner 带着 token 来取任务，就是提交已经生效的证据。
func TestStartAttemptFromUnknown(t *testing.T) {
	h := newHarness(t, withManagedPool)
	a := h.submitManaged()
	h.exec(`UPDATE attempts SET phase='unknown' WHERE id=$1`, a.ref.AttemptId)
	if _, err := a.start(testManagedPlatform); err != nil {
		t.Fatalf("StartAttempt：%v", err)
	}
	if a.phase() != cistore.PhaseRunning {
		t.Fatalf("phase = %s", a.phase())
	}
}

// TestStartAttemptWrongPlatform：平台与 job 不符的执行拿不到任务，attempt 不算开始。
func TestStartAttemptWrongPlatform(t *testing.T) {
	h := newHarness(t, withManagedPool)
	a := h.submitManaged()
	if _, err := a.start("linux/arm64"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v，期望 FailedPrecondition", err)
	}
	if a.phase() != cistore.PhaseSubmitting {
		t.Fatalf("phase = %s", a.phase())
	}
}

// TestAttemptTokenScope：attempt token 只能操作它的那一次 attempt，不能领取 job；注册 Runner 的 access token 也碰不了托管 attempt。
func TestAttemptTokenScope(t *testing.T) {
	h := newHarness(t, withManagedPool)
	ctx := t.Context()
	a, b := h.submitManaged(), h.submitManaged()
	for _, m := range []*managedAttempt{a, b} {
		if _, err := m.start(testManagedPlatform); err != nil {
			t.Fatalf("StartAttempt：%v", err)
		}
	}
	native := h.enrollRunner()

	calls := map[string]func(token string, ref *runnerv1.AttemptRef) error{
		"Heartbeat": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.Heartbeat(ctx, withAuth(tok, &runnerv1.HeartbeatRequest{Ref: ref}))
			return err
		},
		"FetchSecrets": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.FetchSecrets(ctx, withAuth(tok, &runnerv1.FetchSecretsRequest{Ref: ref}))
			return err
		},
		"AppendLog": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.AppendLog(ctx, withAuth(tok, &runnerv1.AppendLogRequest{Ref: ref, Data: []byte("x")}))
			return err
		},
		"PrepareUpload": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.PrepareUpload(ctx, withAuth(tok, &runnerv1.PrepareUploadRequest{Ref: ref}))
			return err
		},
		"PrepareDownload": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.PrepareDownload(ctx, withAuth(tok, &runnerv1.PrepareDownloadRequest{Ref: ref}))
			return err
		},
		"RevokeGitToken": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.RevokeGitToken(ctx, withAuth(tok, &runnerv1.RevokeGitTokenRequest{Ref: ref, OpId: "op-1"}))
			return err
		},
		"Complete": func(tok string, ref *runnerv1.AttemptRef) error {
			_, err := h.client.Complete(ctx, withAuth(tok, &runnerv1.CompleteRequest{Ref: ref, Outcome: runnerv1.Outcome_OUTCOME_FAILED}))
			return err
		},
	}
	for name, call := range calls {
		if err := call(a.token, b.ref); !rpcerr.IsStaleEpoch(err) {
			t.Errorf("%s：用 a 的 token 操作 b，err = %v，期望 STALE_EPOCH", name, err)
		}
		if err := call(native.token, a.ref); !rpcerr.IsStaleEpoch(err) {
			t.Errorf("%s：注册 Runner 操作托管 attempt，err = %v，期望 STALE_EPOCH", name, err)
		}
	}
	if s := h.job(b.job); s.State != store.JobRunning {
		t.Fatalf("b 被别人的 token 结束了：%+v", s)
	}

	// 给旧版 Runner 保留的 FetchCredentials 签出的是 job 级、不会随 attempt 结束吊销的源码 token：attempt token 连自己的 attempt 也不能用它
	if _, err := h.client.FetchCredentials(ctx, withAuth(a.token, &runnerv1.FetchCredentialsRequest{Ref: a.ref})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("attempt token 调 FetchCredentials：err = %v，期望 PermissionDenied", err)
	}
	if _, err := h.client.FetchSecrets(ctx, withAuth(a.token, &runnerv1.FetchSecretsRequest{Ref: a.ref})); err != nil {
		t.Fatalf("attempt token 对自己的 attempt 调 FetchSecrets：%v", err)
	}
	if _, err := h.client.Acquire(ctx, withAuth(a.token, &runnerv1.AcquireRequest{MaxJobs: 1})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("attempt token 调 Acquire：err = %v，期望 Unauthenticated", err)
	}
	if _, err := h.client.StartAttempt(ctx, withAuth(native.token, &runnerv1.StartAttemptRequest{Platform: testManagedPlatform})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("access token 调 StartAttempt：err = %v，期望 PermissionDenied", err)
	}
}

// TestAttemptTokenRejected：作废的、伪造的 token 都被拒绝，Server 明确答复 Unauthenticated（一次性 Runner 据此放弃）。
func TestAttemptTokenRejected(t *testing.T) {
	h := newHarness(t, withManagedPool)
	ctx := t.Context()
	a := h.submitManaged()
	forged, _ := cistore.NewAttemptToken(a.ref.AttemptId)
	for name, tok := range map[string]string{
		"同一个 attempt 的另一个 token": forged,
		"不存在的 attempt":           cistore.AttemptTokenPrefix + "999999-abc",
		"格式不对":                   cistore.AttemptTokenPrefix + "abc",
	} {
		_, err := h.client.StartAttempt(ctx, withAuth(tok, &runnerv1.StartAttemptRequest{Platform: testManagedPlatform}))
		if connect.CodeOf(err) != connect.CodeUnauthenticated || !connect.IsWireError(err) {
			t.Errorf("%s：err = %v，期望 Server 答复的 Unauthenticated", name, err)
		}
	}
	if a.phase() != cistore.PhaseSubmitting {
		t.Fatalf("被拒绝的调用推进了 attempt：%s", a.phase())
	}

	h.exec(`UPDATE attempts SET token_hash=NULL WHERE id=$1`, a.ref.AttemptId)
	if _, err := a.start(testManagedPlatform); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("作废之后的 StartAttempt：err = %v，期望 Unauthenticated", err)
	}
	if _, err := h.client.Heartbeat(ctx, withAuth(a.token, &runnerv1.HeartbeatRequest{Ref: a.ref})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("作废之后的 Heartbeat：err = %v，期望 Unauthenticated", err)
	}
}

// TestStartAttemptCancelled：取消先于首次领取时不标记开始、不下发步骤；已开始后取消、重复调用 StartAttempt 也不再下发步骤。
func TestStartAttemptCancelled(t *testing.T) {
	t.Run("取消先于首次领取", func(t *testing.T) {
		h := newHarness(t, withManagedPool)
		ctx := t.Context()
		a := h.submitManaged()
		var runID int64
		if err := h.db.QueryRow(ctx, `SELECT run_id FROM jobs WHERE id=$1`, a.job).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if err := h.db.Tx(ctx, func(tx pgx.Tx) error { return h.eng.CancelRun(ctx, tx, runID, store.CancelByUser) }); err != nil {
			t.Fatal(err)
		}

		resp, err := a.startResp(testManagedPlatform)
		if err != nil {
			t.Fatalf("StartAttempt：%v", err)
		}
		if !resp.Cancelled || resp.Job != nil {
			t.Fatalf("resp = %+v，期望 cancelled=true 且 job=nil", resp)
		}
		if a.phase() != cistore.PhaseSubmitting {
			t.Fatalf("取消先于领取不应推进到 running：phase=%s", a.phase())
		}
		var started bool
		if err := h.db.QueryRow(ctx, `SELECT j.started_at IS NOT NULL OR a.exec_started_at IS NOT NULL FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id WHERE j.id=$1`, a.job).Scan(&started); err != nil || started {
			t.Fatalf("取消先于领取不应记录开始时间：started=%v，err=%v", started, err)
		}
	})

	t.Run("启动后取消再重试 StartAttempt", func(t *testing.T) {
		h := newHarness(t, withManagedPool)
		a := h.submitManaged()
		if _, err := a.start(testManagedPlatform); err != nil {
			t.Fatalf("首次 StartAttempt：%v", err)
		}
		h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, a.job, store.CancelByUser)
		resp, err := a.startResp(testManagedPlatform)
		if err != nil {
			t.Fatalf("重试 StartAttempt：%v", err)
		}
		if !resp.Cancelled || resp.Job != nil {
			t.Fatalf("resp = %+v，期望 cancelled=true 且 job=nil", resp)
		}
	})
}
