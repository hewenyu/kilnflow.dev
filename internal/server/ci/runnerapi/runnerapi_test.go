package runnerapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestOutcomeFromProto(t *testing.T) {
	for in, want := range map[runnerv1.Outcome]store.Outcome{
		runnerv1.Outcome_OUTCOME_SUCCEEDED:   store.OutcomeSucceeded,
		runnerv1.Outcome_OUTCOME_FAILED:      store.OutcomeFailed,
		runnerv1.Outcome_OUTCOME_INFRA_ERROR: store.OutcomeInfraError,
		runnerv1.Outcome_OUTCOME_CANCELLED:   store.OutcomeCancelled,
		runnerv1.Outcome_OUTCOME_TIMED_OUT:   store.OutcomeTimedOut,
		runnerv1.Outcome(999):                "",
	} {
		if got := outcomeFromProto(in); got != want {
			t.Errorf("outcomeFromProto(%v) = %q，期望 %q", in, got, want)
		}
	}
}

// Runner 上报的空闲 CPU 不是有限值时当作没有上报：不写入 capabilities（否则 store.MustJSON 会 panic），也不参与资源比较。
func TestReportedFreeCPU(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   *runnerv1.RunnerState
		cpu  float64
		ok   bool
	}{
		{"没有状态", nil, 0, false},
		{"没有上报资源", &runnerv1.RunnerState{}, 0, false},
		{"有限值", &runnerv1.RunnerState{Free: &runnerv1.Resources{Cpu: 2.5}}, 2.5, true},
		{"NaN", &runnerv1.RunnerState{Free: &runnerv1.Resources{Cpu: math.NaN()}}, 0, false},
		{"正无穷", &runnerv1.RunnerState{Free: &runnerv1.Resources{Cpu: math.Inf(1)}}, 0, false},
		{"负无穷", &runnerv1.RunnerState{Free: &runnerv1.Resources{Cpu: math.Inf(-1)}}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cpu, ok := reportedFreeCPU(tc.st)
			if cpu != tc.cpu || ok != tc.ok {
				t.Fatalf("reportedFreeCPU = %v, %v，期望 %v, %v", cpu, ok, tc.cpu, tc.ok)
			}
			if tc.st == nil {
				return
			}
			caps := runnerCaps(tc.st)
			if _, has := caps["free_cpu"]; has != tc.ok {
				t.Fatalf("capabilities = %v，期望包含 free_cpu = %v", caps, tc.ok)
			}
			store.MustJSON(caps) // 不应 panic
		})
	}
}

// claimOne 让 Runner 领取一个新的 pending job，返回 job ID 和 attempt。
func (h *harness) claimOne(r *testRunner, opts ...func(*jobRow)) (int64, *runnerv1.AttemptRef) {
	h.t.Helper()
	id := h.pendingJob(opts...)
	jobs := r.mustAcquire(1, 1)
	if jobs[0].JobId != id {
		h.t.Fatalf("应领取 job %d，实际 %d", id, jobs[0].JobId)
	}
	return id, jobs[0].Ref
}

// Heartbeat 续租并记录当前 step；job 被请求取消时返回取消指令；(attempt, epoch) 不是当前值时返回 STALE_EPOCH。
func TestService_Heartbeat(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	other := h.enrollRunner()
	id, ref := h.claimOne(r)

	// 租约快到期时续租
	h.exec(`UPDATE jobs SET lease_expires_at=now()+interval '1 second' WHERE id=$1`, id)
	h.exec(`UPDATE runners SET last_seen_at=now()-interval '1 hour' WHERE id=$1`, r.id)
	resp, err := r.heartbeat(ref, 2)
	if err != nil {
		t.Fatalf("Heartbeat：%v", err)
	}
	s := h.job(id)
	if resp.CancelRequested || s.Lease == nil || time.Until(*s.Lease) < testLeaseTTL-10*time.Second {
		t.Fatalf("应续租约 %v 且没有取消：cancel=%v lease=%v", testLeaseTTL, resp.CancelRequested, s.Lease)
	}
	if resp.LeaseExpiresAt != s.Lease.Unix() {
		t.Fatalf("返回的租约到期时间 %d 应与数据库一致 %d", resp.LeaseExpiresAt, s.Lease.Unix())
	}
	var startedStep bool
	var seen time.Time
	if err := h.db.QueryRow(t.Context(), `SELECT j.started_step, r.last_seen_at FROM attempts a JOIN jobs j ON j.id=a.job_id
		JOIN runners r ON r.id=a.runner_id WHERE a.id=$1`, ref.AttemptId).Scan(&startedStep, &seen); err != nil {
		t.Fatal(err)
	}
	if !startedStep || time.Since(seen) > time.Minute {
		t.Fatalf("应记录已开始执行 step、Runner 在线：started=%v seen=%v", startedStep, seen)
	}

	// 请求取消后，心跳返回取消指令（仍然续租，等 Runner 确认）
	h.exec(`UPDATE jobs SET cancel_requested=true WHERE id=$1`, id)
	if resp, err := r.heartbeat(ref, 3); err != nil || !resp.CancelRequested {
		t.Fatalf("请求取消后心跳应返回取消指令：%+v %v", resp, err)
	}

	tests := []struct {
		name   string
		runner *testRunner
		ref    *runnerv1.AttemptRef
	}{
		{"epoch 过期", r, &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch + 1}},
		{"其他 Runner 的 attempt", other, ref},
		{"attempt 不存在", r, &runnerv1.AttemptRef{AttemptId: ref.AttemptId + 1000, Epoch: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.runner.heartbeat(tc.ref, 0); !rpcerr.IsStaleEpoch(err) {
				t.Fatalf("应返回 STALE_EPOCH：%v", err)
			}
		})
	}
	if _, err := r.heartbeat(nil, 0); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("缺少 AttemptRef 应返回 InvalidArgument：%v", err)
	}

	// job 已经结束（例如被 sweeper 判为超时）：心跳返回 STALE_EPOCH，Runner 据此放弃
	h.exec(`UPDATE jobs SET state='timed_out' WHERE id=$1`, id)
	if _, err := r.heartbeat(ref, 3); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("job 结束后心跳应返回 STALE_EPOCH：%v", err)
	}
}

func TestService_HeartbeatProgressGuard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	other := h.enrollRunner()
	_, ref := h.claimOne(r)

	sendProgress := func(runner *testRunner, target *runnerv1.AttemptRef, detail string) error {
		_, err := h.client.Heartbeat(t.Context(), withAuth(runner.token, &runnerv1.HeartbeatRequest{
			Ref:         target,
			CurrentStep: 1,
			Progress:    &runnerv1.Progress{Phase: runnerv1.Phase_PHASE_STEP, Detail: detail},
		}))
		return err
	}
	if err := sendProgress(r, ref, "initial"); err != nil {
		t.Fatalf("首次心跳：%v", err)
	}
	if err := sendProgress(r, &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch + 1}, "wrong-epoch"); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("旧 epoch 心跳应返回 STALE_EPOCH：%v", err)
	}
	if err := sendProgress(other, ref, "wrong-runner"); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("非归属 Runner 心跳应返回 STALE_EPOCH：%v", err)
	}
	// 即使 job 行暂未切出 running，一旦 attempt 已写入终态 outcome，晚到心跳也不得覆盖 progress。
	h.exec(`UPDATE attempts SET outcome='succeeded' WHERE id=$1`, ref.AttemptId)
	if err := sendProgress(r, ref, "late-overwrite"); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("终态 attempt 的心跳应返回 STALE_EPOCH：%v", err)
	}
	if p := h.progress(ref.AttemptId); p == nil || p.Detail != "initial" {
		t.Fatalf("终态 attempt 进度被意外覆盖：%+v", p)
	}
}

// Complete：结果只接受当前 (attempt, epoch)，并且只提交一次（PLAN #6.1）。
func TestService_Complete(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id, ref := h.claimOne(r)
	manifest := h.putResult("dist", map[string]string{"bin/app": "binary"}, true)
	ok := &runnerv1.CompleteRequest{Ref: ref, Outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED, ResultManifestDigest: manifest, CpuSeconds: 1.5}

	// 旧的 epoch：拒绝
	stale := &runnerv1.CompleteRequest{Ref: &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch - 1}, Outcome: runnerv1.Outcome_OUTCOME_FAILED}
	if err := r.complete(stale); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("旧 epoch 的结果应返回 STALE_EPOCH：%v", err)
	}
	if err := r.complete(ok); err != nil {
		t.Fatalf("Complete：%v", err)
	}
	s := h.job(id)
	if s.State != store.JobSucceeded || s.Result == nil || *s.Result != manifest || s.Lease != nil {
		t.Fatalf("提交成功后 job 应为 succeeded、记录结果、清掉租约：%+v", s)
	}
	var outcome string
	if err := h.db.QueryRow(t.Context(), `SELECT outcome FROM attempts WHERE id=$1`, ref.AttemptId).Scan(&outcome); err != nil {
		t.Fatal(err)
	}
	if outcome != string(store.OutcomeSucceeded) {
		t.Fatalf("attempt 的结果 %s", outcome)
	}
	var runState string
	if err := h.db.QueryRow(t.Context(), `SELECT r.state FROM runs r JOIN jobs j ON j.run_id=r.id WHERE j.id=$1`, id).Scan(&runState); err != nil {
		t.Fatal(err)
	}
	if runState != string(store.RunSucceeded) {
		t.Fatalf("唯一的 job 成功后 run 应为 succeeded：%s", runState)
	}
	// 重复提交（例如响应丢失后重试）：STALE_EPOCH，结果不变
	if err := r.complete(&runnerv1.CompleteRequest{Ref: ref, Outcome: runnerv1.Outcome_OUTCOME_FAILED}); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("重复提交应返回 STALE_EPOCH：%v", err)
	}
	if s := h.job(id); s.State != store.JobSucceeded {
		t.Fatalf("重复提交不应改变结果：%s", s.State)
	}
}

// 重新排队后再次领取：epoch+1，上一次 attempt 的结果不再被接受。
func TestService_Complete_afterRequeue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id, first := h.claimOne(r)

	// 基础设施错误：重新排队
	if err := r.complete(&runnerv1.CompleteRequest{Ref: first, Outcome: runnerv1.Outcome_OUTCOME_INFRA_ERROR, ErrorClass: "infra.prepare", Message: "docker 不可用"}); err != nil {
		t.Fatal(err)
	}
	if s := h.job(id); s.State != store.JobPending || !strings.Contains(s.Reason, "重新排队") {
		t.Fatalf("基础设施错误后应重新排队：%+v", s)
	}
	second := r.mustAcquire(1, 1)[0].Ref
	if second.Epoch != first.Epoch+1 || second.AttemptId == first.AttemptId {
		t.Fatalf("再次领取应 epoch+1 并创建新的 attempt：%+v → %+v", first, second)
	}
	if err := r.complete(&runnerv1.CompleteRequest{Ref: first, Outcome: runnerv1.Outcome_OUTCOME_FAILED}); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("上一次 attempt 的结果应返回 STALE_EPOCH：%v", err)
	}
	if err := r.complete(&runnerv1.CompleteRequest{Ref: second, Outcome: runnerv1.Outcome_OUTCOME_FAILED, ExitCode: 2}); err != nil {
		t.Fatal(err)
	}
	if s := h.job(id); s.State != store.JobFailed || s.Reason != "step 退出码 2" || s.AttemptCount != 2 {
		t.Fatalf("当前 attempt 的失败应生效：%+v", s)
	}
}

// 成功的结果必须完整：manifest 无效或引用的文件没有上传时按 infra.upload 处理（重新排队），
// 缺少 outcome 时返回 InvalidArgument。
func TestService_Complete_verifyResult(t *testing.T) {
	t.Parallel()
	putOutput := func(h *harness, files []cas.FileEntry) string {
		od := h.putBlob(store.MustJSON(cas.OutputManifest{Schema: cas.OutputSchema, Files: files}))
		return h.putBlob(store.MustJSON(cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"dist": od}}))
	}
	tests := []struct {
		name     string
		manifest func(h *harness) string
		reason   string
	}{
		{"digest 无效", func(*harness) string { return "not-a-digest" }, "digest 无效"},
		{"manifest 不存在", func(*harness) string { return cas.Digest([]byte("missing")) }, "读取结果 manifest"},
		{"schema 不对", func(h *harness) string { return h.putBlob([]byte(`{"schema":"other"}`)) }, "schema 不正确"},
		{"输出的文件没有上传", func(h *harness) string { return h.putResult("dist", map[string]string{"app": "data"}, false) }, "没有上传"},
		{"文件路径越界", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: "../evil", Digest: d, Size: 4}})
		}, "文件路径无效"},
		{"文件路径含反斜杠", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: `a\b`, Digest: d, Size: 4}})
		}, "文件路径无效"},
		{"文件路径绝对路径", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: "/etc/passwd", Digest: d, Size: 4}})
		}, "文件路径无效"},
		{"文件路径重复", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: "app", Digest: d, Size: 4}, {Path: "app", Digest: d, Size: 4}})
		}, "重复文件路径"},
		{"路径与上层条目冲突", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: "a", Digest: d, Size: 4}, {Path: "a/b", Digest: d, Size: 4}})
		}, "上层条目"},
		{"符号链接目标越界", func(h *harness) string {
			return putOutput(h, []cas.FileEntry{{Path: "dir/link", Symlink: "../../outside"}})
		}, "目标越界或循环"},
		{"符号链接链式越界", func(h *harness) string {
			return putOutput(h, []cas.FileEntry{
				{Path: "a/sub", Symlink: ".."},
				{Path: "a/escape", Symlink: "sub/../outside"},
			})
		}, "目标越界或循环"},
		{"符号链接循环", func(h *harness) string {
			return putOutput(h, []cas.FileEntry{
				{Path: "a", Symlink: "b"},
				{Path: "b", Symlink: "a"},
			})
		}, "目标越界或循环"},
		{"文件声明大小与实际不符", func(h *harness) string {
			d := h.putBlob([]byte("data"))
			return putOutput(h, []cas.FileEntry{{Path: "app", Digest: d, Size: 999}})
		}, "大小不符"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.enrollRunner()
			id, ref := h.claimOne(r)
			if err := r.complete(&runnerv1.CompleteRequest{Ref: ref, Outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED, ResultManifestDigest: tc.manifest(h)}); err != nil {
				t.Fatalf("Complete：%v", err)
			}
			s := h.job(id)
			if s.State != store.JobPending || !strings.Contains(s.Reason, "infra.upload") || !strings.Contains(s.Reason, tc.reason) {
				t.Fatalf("结果不完整应按 infra.upload 重新排队，原因包含 %q：%+v", tc.reason, s)
			}
		})
	}
	t.Run("缺少 outcome", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		r := h.enrollRunner()
		_, ref := h.claimOne(r)
		if err := r.complete(&runnerv1.CompleteRequest{Ref: ref}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("缺少 outcome 应返回 InvalidArgument：%v", err)
		}
	})
}

// PrepareUpload 只为 CAS 中还没有的对象签发上传地址；PrepareDownload 仅允许当前 job 上游输出中的对象，
// 跨 job 对象返回 PermissionDenied，缺失对象返回 NotFound。签发的地址只能用于对应的操作。
func TestService_PrepareUploadDownload(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	have := h.putBlob([]byte("already there"))
	h.exec(`INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, 13, now()-interval '1 day')`, have)
	missing := cas.Digest([]byte("new object"))
	unrelated := h.putBlob([]byte("other job secret artifact"))
	// 文件在、blobs 中没有记录（记录已被保留策略的清理删除，PLAN #10.4）：同样要求重新上传
	orphan := h.putBlob([]byte("no record"))

	omDigest := h.putBlob(store.MustJSON(cas.OutputManifest{
		Schema: cas.OutputSchema,
		Files: []cas.FileEntry{
			{Path: "have.txt", Digest: have, Size: 13},
			{Path: "missing.txt", Digest: missing, Size: 10},
		},
	}))
	rmDigest := h.putBlob(store.MustJSON(cas.ResultManifest{
		Schema:  cas.ResultSchema,
		Outputs: map[string]string{"dist": omDigest},
	}))
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/arm64', 'oci', 'succeeded', $2)`, run, rmDigest)
	h.addJob(run, func(j *jobRow) {
		j.spec.Fetch = []workflow.FetchRef{{JobKey: "build", Output: "dist", To: "in/"}}
	})
	ref := r.mustAcquire(1, 1)[0].Ref

	up, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{
		Ref:   ref,
		Blobs: []*runnerv1.BlobRef{{Digest: have}, {Digest: missing}, {Digest: orphan}},
	}))
	if err != nil {
		t.Fatalf("PrepareUpload：%v", err)
	}
	if up.Msg.ChunkSize != cas.DefaultChunkSize {
		t.Fatalf("PrepareUpload ChunkSize = %d，期望 %d", up.Msg.ChunkSize, cas.DefaultChunkSize)
	}
	if len(up.Msg.Uploads) != 2 || up.Msg.Uploads[0].Digest != missing || up.Msg.Uploads[1].Digest != orphan {
		t.Fatalf("只应为缺少的对象和没有记录的对象签发上传地址：%+v", up.Msg.Uploads)
	}
	checkURL(t, h, up.Msg.Uploads[0].Url, missing, auth.CASOpPut)
	var refreshed time.Time
	if err := h.db.QueryRow(t.Context(), `SELECT last_ref_at FROM blobs WHERE digest=$1`, have).Scan(&refreshed); err != nil || time.Since(refreshed) > time.Minute {
		t.Fatalf("已有对象应刷新引用时间：%v %v", refreshed, err)
	}
	if _, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{Ref: ref, Blobs: []*runnerv1.BlobRef{{Digest: "md5:x"}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("无效的 digest 应返回 InvalidArgument：%v", err)
	}
	tooMany := make([]*runnerv1.BlobRef, maxPrepareUploadBlobs+1)
	for i := range tooMany {
		tooMany[i] = &runnerv1.BlobRef{Digest: missing, Size: 10}
	}
	for _, tc := range []struct {
		name  string
		blobs []*runnerv1.BlobRef
	}{
		{"超过批次上限", tooMany},
		{"负数大小", []*runnerv1.BlobRef{{Digest: missing, Size: -1}}},
		{"超过最大对象大小", []*runnerv1.BlobRef{{Digest: missing, Size: cas.MaxObjectSize + 1}}},
		{"已有对象非零大小冲突", []*runnerv1.BlobRef{{Digest: have, Size: 999}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{Ref: ref, Blobs: tc.blobs})); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("%s 应返回 InvalidArgument，实际：%v", tc.name, err)
			}
		})
	}

	down, err := h.client.PrepareDownload(t.Context(), withAuth(r.token, &runnerv1.PrepareDownloadRequest{Ref: ref, Digests: []string{omDigest, have}}))
	if err != nil {
		t.Fatalf("PrepareDownload：%v", err)
	}
	if len(down.Msg.Downloads) != 2 {
		t.Fatalf("下载地址：%+v", down.Msg.Downloads)
	}
	checkURL(t, h, down.Msg.Downloads[0].Url, omDigest, auth.CASOpGet)
	checkURL(t, h, down.Msg.Downloads[1].Url, have, auth.CASOpGet)
	if _, err := h.client.PrepareDownload(t.Context(), withAuth(r.token, &runnerv1.PrepareDownloadRequest{Ref: ref, Digests: []string{unrelated}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("跨 job 的无关对象应返回 PermissionDenied：%v", err)
	}
	if _, err := h.client.PrepareDownload(t.Context(), withAuth(r.token, &runnerv1.PrepareDownloadRequest{Ref: ref, Digests: []string{missing}})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("上游声明但 CAS 不存在的对象应返回 NotFound：%v", err)
	}
	if _, err := h.client.PrepareDownload(t.Context(), withAuth(r.token, &runnerv1.PrepareDownloadRequest{Ref: ref, Digests: []string{"sha256:../x"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("无效的 digest 应返回 InvalidArgument：%v", err)
	}

	// 不是当前 attempt 的请求：STALE_EPOCH，不签发地址
	stale := &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch + 1}
	if _, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{Ref: stale, Blobs: []*runnerv1.BlobRef{{Digest: missing}}})); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("PrepareUpload 应返回 STALE_EPOCH：%v", err)
	}
	if _, err := h.client.PrepareDownload(t.Context(), withAuth(r.token, &runnerv1.PrepareDownloadRequest{Ref: stale, Digests: []string{have}})); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("PrepareDownload 应返回 STALE_EPOCH：%v", err)
	}
}

// TestService_PrepareUploadRepairsPendingSizeAndNegotiatesChunkSize：
// 分片上传完成原子改名后若未写回 blobs.size（仍为 0 占位行），后续续签调用 PrepareUpload 命中已有文件时必须一并校准 blobs.size，
// 同时核对不同 CASChunkSize 配置下的分片大小协商边界。
func TestService_PrepareUploadRepairsPendingSizeAndNegotiatesChunkSize(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		cfgChunk  int64
		wantChunk int64
	}{
		{name: "零值取默认分片大小", cfgChunk: 0, wantChunk: cas.DefaultChunkSize},
		{name: "负值取默认分片大小", cfgChunk: -1, wantChunk: cas.DefaultChunkSize},
		{name: "自定义分片大小原样下发", cfgChunk: 16 << 20, wantChunk: 16 << 20},
		{name: "超出客户端上限截断到 MaxChunkSize", cfgChunk: cas.MaxChunkSize + 1, wantChunk: cas.MaxChunkSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(o *harnessOpts) { o.casChunkSize = tc.cfgChunk })
			r := h.enrollRunner()
			_, ref := h.claimOne(r)

			payload := bytes.Repeat([]byte("chunked-renamed-before-db-update-"), 256)
			total := int64(len(payload))
			digest := cas.Digest(payload)

			// 模拟建会话时写入了 size=0 占位行，最终分片已完成 rename 落盘，但连接中断导致 recordBlobDone 未执行
			h.exec(`INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, 0, now()-interval '1 hour')`, digest)
			uploadID, err := h.cas.CreateUpload(t.Context(), digest, total)
			if err != nil {
				t.Fatal(err)
			}
			if _, complete, err := h.cas.AppendUpload(t.Context(), digest, uploadID, 0, 1024, bytes.NewReader(payload[:1024])); err != nil || complete {
				t.Fatalf("首片 AppendUpload = (%v, %v)", complete, err)
			}
			if _, complete, err := h.cas.AppendUpload(t.Context(), digest, uploadID, 1024, total-1024, bytes.NewReader(payload[1024:])); err != nil || !complete {
				t.Fatalf("末片 AppendUpload = (%v, %v)", complete, err)
			}

			up, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{
				Ref:   ref,
				Blobs: []*runnerv1.BlobRef{{Digest: digest, Size: total}},
			}))
			if err != nil {
				t.Fatalf("PrepareUpload：%v", err)
			}
			if up.Msg.ChunkSize != tc.wantChunk {
				t.Fatalf("ChunkSize = %d，期望 %d", up.Msg.ChunkSize, tc.wantChunk)
			}
			if len(up.Msg.Uploads) != 0 {
				t.Fatalf("磁盘与占位行均存在时不应要求重传：uploads=%+v", up.Msg.Uploads)
			}

			var dbSize int64
			var refreshed time.Time
			if err := h.db.QueryRow(t.Context(), `SELECT size, last_ref_at FROM blobs WHERE digest=$1`, digest).Scan(&dbSize, &refreshed); err != nil {
				t.Fatal(err)
			}
			if dbSize != total || time.Since(refreshed) > time.Minute {
				t.Fatalf("PrepareUpload 后 blobs = (size=%d, last_ref_at=%v)，期望 size=%d 且刷新时间", dbSize, refreshed, total)
			}
		})
	}
}

// checkURL 检查预签名地址指向 digest，签名对 op 有效、对另一种操作无效，有效期约为 casURLTTL。
func checkURL(t *testing.T, h *harness, raw, digest, op string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/cas/"+digest || q.Get("op") != op {
		t.Fatalf("地址 %s 应指向 /cas/%s?op=%s", raw, digest, op)
	}
	if !h.keys.CheckCASSig(op, digest, q.Get("exp"), q.Get("sig")) {
		t.Fatalf("地址 %s 的签名应对 %s 有效", raw, op)
	}
	otherOp := auth.CASOpGet
	if op == auth.CASOpGet {
		otherOp = auth.CASOpPut
	}
	if h.keys.CheckCASSig(otherOp, digest, q.Get("exp"), q.Get("sig")) {
		t.Fatalf("地址 %s 的签名不应对 %s 有效", raw, otherOp)
	}
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Until(time.Unix(exp, 0)) < casURLTTL-time.Minute || time.Until(time.Unix(exp, 0)) > casURLTTL {
		t.Fatalf("有效期应约为 %v：exp=%s", casURLTTL, q.Get("exp"))
	}
}

// AppendLog 按 offset 去重（重传幂等），job 结束后仍可补传；其他 Runner 不能写。
func TestService_AppendLog(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	other := h.enrollRunner()
	id, ref := h.claimOne(r)
	appendLog := func(r *testRunner, off int64, data string) (int64, error) {
		resp, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{Ref: ref, Offset: off, Data: []byte(data)}))
		if err != nil {
			return 0, err
		}
		return resp.Msg.Committed, nil
	}
	if n, err := appendLog(r, 0, "hello\n"); err != nil || n != 6 {
		t.Fatalf("第一段：%d %v", n, err)
	}
	if n, err := appendLog(r, 0, "hello\n"); err != nil || n != 6 {
		t.Fatalf("重传同一段应幂等：%d %v", n, err)
	}
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, id)
	if n, err := appendLog(r, 6, "bye\n"); err != nil || n != 10 {
		t.Fatalf("job 结束后应允许补传：%d %v", n, err)
	}
	if _, err := appendLog(r, 100, "gap"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("offset 不连续应返回 FailedPrecondition：%v", err)
	}
	if _, err := appendLog(r, -4, "negative"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("负的 offset 应返回 InvalidArgument：%v", err)
	}
	if n, err := appendLog(r, 10, ""); err != nil || n != 10 {
		t.Fatalf("负的 offset 不应写入日志：%d %v", n, err)
	}
	if _, err := appendLog(other, 10, "x"); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("其他 Runner 写日志应返回 STALE_EPOCH：%v", err)
	}
}

// 租约过期、被 Server 判为失联的 attempt 已被取代（job 可能已被其他 Runner 重新领取）：与 Heartbeat、Complete 一样
// 返回 STALE_EPOCH，不再接受日志。
func TestService_AppendLog_lostAttempt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id, ref := h.claimOne(r)
	// 与 sweeper 处理过期租约相同
	if err := h.db.Tx(t.Context(), func(tx pgx.Tx) error {
		j, err := cistore.GetJob(t.Context(), tx, id, true)
		if err != nil {
			return err
		}
		return h.svc.engine.FinishAttempt(t.Context(), tx, j, engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: engine.ErrClassLost}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if s := h.job(id); s.State != store.JobPending {
		t.Fatalf("租约过期后 job 应重新排队：%+v", s)
	}
	_, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{Ref: ref, Offset: 0, Data: []byte("late\n")}))
	if !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("已判为失联的 attempt 写日志应返回 STALE_EPOCH：%v", err)
	}
}

func TestService_AppendLog_purgedAndRerun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	oldJob := h.addJob(run)
	oldRef := r.mustAcquire(1, 1)[0].Ref

	// 模拟该 run 在旧 job 创建之后完成过一次保留期清理并删除日志。
	h.exec(`UPDATE jobs SET created_at=now() - interval '2 hours', state='succeeded' WHERE id=$1`, oldJob)
	h.exec(`UPDATE runs SET purged_at=now() - interval '1 hour' WHERE id=$1`, run)
	if err := h.svc.logs.Delete(oldRef.AttemptId); err != nil {
		t.Fatal(err)
	}

	for _, off := range []int64{0, 10} {
		if _, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
			Ref: oldRef, Offset: off, Data: []byte("late\n"),
		})); !rpcerr.IsStaleEpoch(err) {
			t.Fatalf("已清理 job 写日志（offset=%d）应返回 STALE_EPOCH：%v", off, err)
		}
	}
	if _, err := os.Stat(filepath.Join(h.logDir, fmt.Sprintf("%d.log", oldRef.AttemptId))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("已清理 job 不应重建日志文件：%v", err)
	}

	// 关键回归：对已清理 run 发起重跑时 runs.purged_at 仍非空，但新 job 的 created_at >= purged_at，新 attempt 必须能正常写日志。
	rerunJob := h.addJob(run, func(j *jobRow) { j.name = "build-rerun" })
	h.exec(`UPDATE jobs SET rerun=1, created_at=now() WHERE id=$1`, rerunJob)
	rerunRef := r.mustAcquire(1, 1)[0].Ref
	resp, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
		Ref: rerunRef, Offset: 0, Data: []byte("rerun-ok\n"),
	}))
	if err != nil || resp.Msg.Committed != 9 {
		t.Fatalf("重跑后的新 attempt 写日志应成功：resp=%+v err=%v", resp, err)
	}
}

func TestService_FetchCredentialsUnimplemented(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, err := h.client.FetchCredentials(t.Context(), withAuth(r.token, &runnerv1.FetchCredentialsRequest{}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("FetchCredentials 错误 = %v，期望 CodeUnimplemented", err)
	}
}

// fetch 的上游输出写进 JobSpec：Runner 按 manifest digest 下载上游产物。
func TestService_Acquire_fetchSpec(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	result := h.putResult("dist", map[string]string{"app": "binary"}, true)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/arm64', 'oci', 'succeeded', $2)`, run, result)
	h.addJob(run, func(j *jobRow) {
		j.spec.Fetch = []workflow.FetchRef{{JobKey: "build", Output: "dist", To: "in/"}}
	})
	spec := r.mustAcquire(1, 1)[0]
	var rm cas.ResultManifest
	if err := cas.ReadJSON(t.Context(), h.cas, result, &rm); err != nil {
		t.Fatal(err)
	}
	if len(spec.Fetch) != 1 || spec.Fetch[0].From != "build.dist" || spec.Fetch[0].To != "in/" || spec.Fetch[0].ManifestDigest != rm.Outputs["dist"] {
		t.Fatalf("Fetch = %+v，期望来自 build.dist、manifest %s", spec.Fetch, rm.Outputs["dist"])
	}
}

// 无法生成 JobSpec 的 job（上游缺少声明的输出）置为失败，不回滚整次领取：同一次领取中的其他 job 照常领到，
// 坏 job 也不会一直排在候选最前面、让所有 Runner 都领不到 job。
func TestService_Acquire_badSpecFailsJob(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	result := h.putResult("dist", map[string]string{"app": "binary"}, true)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/arm64', 'oci', 'succeeded', $2)`, run, result)
	bad := h.addJob(run, func(j *jobRow) {
		j.priority = 2 // 排在候选最前面
		j.spec.Fetch = []workflow.FetchRef{{JobKey: "build", Output: "missing", To: "in/"}}
	})
	good := h.addJob(run)
	specs := r.mustAcquire(2, 1)
	if specs[0].JobId != good || specs[0].Ref.GetAttemptId() == 0 || specs[0].Ref.GetEpoch() != 1 {
		t.Fatalf("领到 job %d（attempt %v），期望 job %d 且带 attempt", specs[0].JobId, specs[0].Ref, good)
	}
	if s := h.job(bad); s.State != store.JobFailed || !strings.Contains(s.Reason, "没有名为 missing 的输出") || s.Attempt != nil {
		t.Fatalf("坏 job = %+v，期望 failed、原因说明缺少输出、没有 attempt", s)
	}
}

// fetch 的上游不在这次运行中、上游的结果 manifest 已损坏时同样只让这个 job 失败：
// 之前这两种情况返回内部错误、回滚整次领取，排在最前面的坏 job 让所有兼容的 Runner 都领不到 job。
func TestService_Acquire_badFetchUpstreamFailsJob(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// upstream 在 run 中准备上游 job，返回 fetch 的 job_key
		upstream func(h *harness, run int64) string
		reason   string
	}{
		{
			name:     "上游不存在",
			upstream: func(*harness, int64) string { return "gone" },
			reason:   "fetch 的上游 gone 不存在",
		},
		{
			name: "上游结果损坏",
			upstream: func(h *harness, run int64) string {
				result := h.putResult("dist", map[string]string{"app": "binary"}, true)
				p, err := h.cas.Path(result)
				if err != nil {
					h.t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("garbage"), 0o600); err != nil {
					h.t.Fatal(err)
				}
				h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
					VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/arm64', 'oci', 'succeeded', $2)`, run, result)
				return "build"
			},
			reason: "内容损坏",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.enrollRunner()
			run := h.addRun(h.addRepo())
			key := tc.upstream(h, run)
			bad := h.addJob(run, func(j *jobRow) {
				j.priority = 2 // 排在候选最前面
				j.spec.Fetch = []workflow.FetchRef{{JobKey: key, Output: "dist", To: "in/"}}
			})
			good := h.addJob(run)
			if specs := r.mustAcquire(2, 1); specs[0].JobId != good {
				t.Fatalf("领到 job %d，期望 %d", specs[0].JobId, good)
			}
			if s := h.job(bad); s.State != store.JobFailed || !strings.Contains(s.Reason, tc.reason) {
				t.Fatalf("坏 job = %+v，期望 failed、原因包含 %q", s, tc.reason)
			}
		})
	}
}

// 日志存储故障（这里让日志文件的位置是一个目录）是 Server 的内部错误：返回可重试的 CodeInternal 并记录日志，
// 不能和 offset 不连续一样当作 FailedPrecondition（不记录、Runner 也不重试）。
func TestService_AppendLog_storageError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, ref := h.claimOne(r)
	if err := os.Mkdir(filepath.Join(h.logDir, fmt.Sprintf("%d.log", ref.AttemptId)), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{Ref: ref, Offset: 0, Data: []byte("hello\n")}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("日志存储故障应返回 CodeInternal：%v", err)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "Runner API 内部错误") || !strings.Contains(logs, "AppendLog") {
		t.Fatalf("应记录内部错误日志：%s", logs)
	}
}

// 数据库等内部错误经 ErrorInterceptor 变成 CodeInternal 并记录日志；返回给 Runner 的仍是可重试的错误。
func TestService_internalErrorThroughInterceptor(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, ref := h.claimOne(r)
	have := h.putBlob([]byte("blob"))
	h.exec(`ALTER TABLE blobs RENAME TO blobs_gone`) // 让刷新引用时间的 UPDATE 失败
	_, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{Ref: ref, Blobs: []*runnerv1.BlobRef{{Digest: have}}}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("数据库错误应返回 CodeInternal：%v", err)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "Runner API 内部错误") || !strings.Contains(logs, "PrepareUpload") {
		t.Fatalf("应记录内部错误日志：%s", logs)
	}
}

// 注册和认证时的内部错误（数据库等）不能当作拒绝返回：经 ErrorInterceptor 变成可重试的 CodeInternal 并记录日志，
// 而不是 PermissionDenied（Runner 不重试）或 Unauthenticated。
func TestService_enrollAuthenticateInternalError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	tok, _, err := auth.CreateEnrollToken(t.Context(), h.db, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`ALTER TABLE enrollment_tokens RENAME TO enrollment_tokens_gone`)
	h.exec(`ALTER TABLE auth_nonces RENAME TO auth_nonces_gone`)
	_, err = h.client.Enroll(t.Context(), connect.NewRequest(&runnerv1.EnrollRequest{Token: tok, Name: "db-down", PublicKey: pub}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("Enroll 遇到数据库错误应返回 CodeInternal：%v", err)
	}
	_, err = h.client.Authenticate(t.Context(), connect.NewRequest(r.authRequest(time.Now(), randNonce())))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("Authenticate 遇到数据库错误应返回 CodeInternal：%v", err)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "Enroll") || !strings.Contains(logs, "Authenticate") {
		t.Fatalf("应记录内部错误日志：%s", logs)
	}
}

// Heartbeat 保存 Runner 上报的进度（换算成时间）；旧版 Runner 不上报时不保存，没有上报进度的心跳不覆盖。
func TestService_HeartbeatProgress(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, ref := h.claimOne(r)
	if _, err := r.heartbeat(ref, 2); err != nil {
		t.Fatalf("Heartbeat：%v", err)
	}
	// 旧版 Runner 不上报进度：不保存
	if got := h.progress(ref.AttemptId); got != nil {
		t.Fatalf("没有上报进度时应为空：%+v", got)
	}
	// 上报的进度换算成时间后保存；之后没有上报进度的心跳不覆盖
	_, err := r.h.client.Heartbeat(t.Context(), withAuth(r.token, &runnerv1.HeartbeatRequest{Ref: ref, CurrentStep: 2, Progress: &runnerv1.Progress{
		Phase: runnerv1.Phase_PHASE_UPLOAD, Detail: "上传产物到 Kiln Server", PhaseElapsedMs: 90_000, IdleMs: 2_000,
		FilesTotal: 1, BytesTotal: 1000, BytesSent: 400, FilesSkipped: 2, Retries: 1, LastError: "HTTP 502",
	}}))
	if err != nil {
		t.Fatalf("Heartbeat：%v", err)
	}
	if _, err := r.heartbeat(ref, 2); err != nil {
		t.Fatalf("Heartbeat：%v", err)
	}
	p := h.progress(ref.AttemptId)
	now := time.Now().Unix()
	if p == nil || p.Phase != store.PhaseUpload || p.Detail != "上传产物到 Kiln Server" || p.Step != 2 || p.FilesTotal != 1 ||
		p.BytesTotal != 1000 || p.BytesSent != 400 || p.FilesSkipped != 2 || p.Retries != 1 || p.LastError != "HTTP 502" {
		t.Fatalf("保存的进度 = %+v", p)
	}
	if d := now - p.PhaseStartedAt; d < 89 || d > 100 {
		t.Errorf("阶段开始时间应为约 90 秒前：%d", d)
	}
	if d := now - p.MovedAt; d < 1 || d > 10 {
		t.Errorf("最近进展时间应为约 2 秒前：%d", d)
	}
}

// 只领一个 job、队首的坏 job（job 本身的问题）在准备时被置为失败时，这次领取立即从队首重新考察并领到下一个 job，
// 不等长轮询到期被唤醒：失败的 job 已经离开队列，队列此刻已经变了。
func TestService_Acquire_badSpecReexaminesQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	result := h.putResult("dist", map[string]string{"app": "binary"}, true)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/arm64', 'oci', 'succeeded', $2)`, run, result)
	bad := h.addJob(run, func(j *jobRow) {
		j.priority = 2 // 排在候选最前面，容量只够它一个
		j.spec.Fetch = []workflow.FetchRef{{JobKey: "build", Output: "missing", To: "in/"}}
	})
	good := h.addJob(run)
	if specs := r.mustAcquire(1, 1); specs[0].JobId != good {
		t.Fatalf("领到 job %d，期望重新考察后领到 %d", specs[0].JobId, good)
	}
	if s := h.job(bad); s.State != store.JobFailed {
		t.Fatalf("坏 job = %+v，期望 failed", s)
	}
}

// TestFinitePositive：Runner 上报的数值只有有限的正数才写入数据库（NaN、±Inf、0 和负数都不写）。
func TestFinitePositive(t *testing.T) {
	t.Parallel()
	cases := []struct {
		v    float64
		want bool
	}{
		{1.5, true},
		{0.001, true},
		{0, false},
		{-1, false},
		{math.NaN(), false},
		{math.Inf(1), false},
		{math.Inf(-1), false},
	}
	for _, c := range cases {
		if got := finitePositive(c.v); got != c.want {
			t.Errorf("finitePositive(%v) = %v，期望 %v", c.v, got, c.want)
		}
	}
}

func TestVerifyOutputEntries(t *testing.T) {
	t.Parallel()
	okDigest := cas.Digest([]byte("data"))
	valid := []cas.FileEntry{
		{Path: "bin/app", Digest: okDigest, Size: 4, Exec: true},
		{Path: "bin/latest", Symlink: "app"},
		{Path: "dir/sub/link", Symlink: "../.."},
	}
	if err := verifyOutputEntries("dist", valid); err != nil {
		t.Fatalf("合法输出应通过校验：%v", err)
	}
	cases := []struct {
		name    string
		files   []cas.FileEntry
		wantErr string
	}{
		{"空路径", []cas.FileEntry{{Path: "", Digest: okDigest, Size: 4}}, "文件路径无效"},
		{"上级目录越界", []cas.FileEntry{{Path: "../evil", Digest: okDigest, Size: 4}}, "文件路径无效"},
		{"绝对路径", []cas.FileEntry{{Path: "/etc/passwd", Digest: okDigest, Size: 4}}, "文件路径无效"},
		{"反斜杠", []cas.FileEntry{{Path: `a\b`, Digest: okDigest, Size: 4}}, "文件路径无效"},
		{"盘符", []cas.FileEntry{{Path: "C:/a", Digest: okDigest, Size: 4}}, "文件路径无效"},
		{"重复路径", []cas.FileEntry{{Path: "a", Digest: okDigest, Size: 4}, {Path: "a", Digest: okDigest, Size: 4}}, "重复文件路径"},
		{"父路径冲突", []cas.FileEntry{{Path: "a", Digest: okDigest, Size: 4}, {Path: "a/b", Digest: okDigest, Size: 4}}, "上层条目"},
		{"符号链接带 digest", []cas.FileEntry{{Path: "l", Symlink: "a", Digest: okDigest}}, "不能携带"},
		{"符号链接绝对目标", []cas.FileEntry{{Path: "l", Symlink: "/etc/passwd"}}, "目标越界或循环"},
		{"符号链接越界", []cas.FileEntry{{Path: "d/l", Symlink: "../../out"}}, "目标越界或循环"},
		{"符号链接链式越界", []cas.FileEntry{{Path: "a/s", Symlink: ".."}, {Path: "a/e", Symlink: "s/../out"}}, "目标越界或循环"},
		{"符号链接循环", []cas.FileEntry{{Path: "a", Symlink: "b"}, {Path: "b", Symlink: "a"}}, "目标越界或循环"},
		{"负数大小", []cas.FileEntry{{Path: "a", Digest: okDigest, Size: -1}}, "大小无效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := verifyOutputEntries("dist", tc.files); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("verifyOutputEntries = %v，期望包含 %q", err, tc.wantErr)
			}
		})
	}
}

func TestService_Complete_attemptProfile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()

	// 1. 完整画像字段（含 OOM 与缓存命中）落库并可由 cistore.AttemptsByJob 读回。
	job1, ref1 := h.claimOne(r)
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:             ref1,
		Outcome:         runnerv1.Outcome_OUTCOME_FAILED,
		ErrorClass:      "user.oom",
		ExitCode:        137,
		Message:         "内存超限",
		PrepareMs:       1250,
		StepMs:          48200,
		UploadMs:        310,
		PeakMemoryBytes: 512 << 20,
		OomKilled:       true,
		CacheHits:       map[string]bool{"git": true, "image": false, "runtime": true, "toolcache": false},
	}); err != nil {
		t.Fatalf("Complete(带画像)：%v", err)
	}
	attempts1, err := cistore.AttemptsByJob(t.Context(), h.db, job1)
	if err != nil || len(attempts1) != 1 || attempts1[0].ID != ref1.AttemptId {
		t.Fatalf("AttemptsByJob(1)：%v err=%v", attempts1, err)
	}
	a1 := attempts1[0]
	if a1.PrepareMS == nil || *a1.PrepareMS != 1250 ||
		a1.StepMS == nil || *a1.StepMS != 48200 ||
		a1.UploadMS == nil || *a1.UploadMS != 310 ||
		a1.PeakMemoryBytes == nil || *a1.PeakMemoryBytes != 512<<20 ||
		!a1.OOMKilled ||
		len(a1.CacheHits) != 4 || !a1.CacheHits["git"] || a1.CacheHits["image"] || !a1.CacheHits["runtime"] || a1.CacheHits["toolcache"] {
		t.Fatalf("画像字段持久化不符：%+v", a1)
	}

	// 2. 负数会被钳制为 0（存库为 NULL），旧版全空请求保持兼容。
	job2, ref2 := h.claimOne(r)
	manifest := h.putResult("dist", map[string]string{"a": "b"}, true)
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:                  ref2,
		Outcome:              runnerv1.Outcome_OUTCOME_SUCCEEDED,
		ResultManifestDigest: manifest,
		PrepareMs:            -10,
		StepMs:               -20,
		UploadMs:             -30,
		PeakMemoryBytes:      -40,
	}); err != nil {
		t.Fatalf("Complete(负数与空值)：%v", err)
	}
	attempts2, err := cistore.AttemptsByJob(t.Context(), h.db, job2)
	if err != nil || len(attempts2) != 1 || attempts2[0].ID != ref2.AttemptId {
		t.Fatalf("AttemptsByJob(2)：%v err=%v", attempts2, err)
	}
	a2 := attempts2[0]
	if a2.PrepareMS != nil || a2.StepMS != nil || a2.UploadMS != nil || a2.PeakMemoryBytes != nil || a2.OOMKilled || len(a2.CacheHits) != 0 {
		t.Fatalf("旧版空值/负数钳制后应为空：%+v", a2)
	}
}
