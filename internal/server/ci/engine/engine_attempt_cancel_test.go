package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestNextState(t *testing.T) {
	e := New(Config{InfraRetryMax: 2}, Deps{})
	tests := []struct {
		name  string
		job   cistore.Job
		res   AttemptResult
		want  store.JobState
		inMsg string
	}{
		{"成功", cistore.Job{}, AttemptResult{Outcome: store.OutcomeSucceeded}, store.JobSucceeded, ""},
		{"失败带消息", cistore.Job{}, AttemptResult{Outcome: store.OutcomeFailed, Message: "boom"}, store.JobFailed, "boom"},
		{"失败只有退出码", cistore.Job{}, AttemptResult{Outcome: store.OutcomeFailed, ExitCode: 3}, store.JobFailed, "退出码 3"},
		{"超时", cistore.Job{}, AttemptResult{Outcome: store.OutcomeTimedOut}, store.JobTimedOut, "超时"},
		{"取消", cistore.Job{}, AttemptResult{Outcome: store.OutcomeCancelled}, store.JobCancelled, "已取消"},
		{"基础设施错误时已请求取消", cistore.Job{CancelRequested: true}, AttemptResult{Outcome: store.OutcomeInfraError}, store.JobCancelled, "已取消"},
		{"有副作用且已开始", cistore.Job{Effects: true, StartedStep: true}, AttemptResult{Outcome: store.OutcomeInfraError}, store.JobFailed, "不自动重试"},
		{"重试次数内重新排队", cistore.Job{AttemptCount: 2}, AttemptResult{Outcome: store.OutcomeInfraError}, store.JobPending, "重新排队"},
		{"超过重试次数", cistore.Job{AttemptCount: 3}, AttemptResult{Outcome: store.OutcomeInfraError}, store.JobFailed, "已重试 2 次"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, msg := e.nextState(&tt.job, tt.res)
			if got != tt.want || !strings.Contains(msg, tt.inMsg) {
				t.Fatalf("nextState = %s, %q；期望 %s，包含 %q", got, msg, tt.want, tt.inMsg)
			}
		})
	}
}

// TestFinishAttempt：attempt 结束后 job 的状态、原因、结果和 attempt 记录（PLAN #6.1 的 running 行）。
func TestFinishAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tests := []struct {
		name string
		opts jobOpts
		// prepare 在领取之后、结束之前修改 job（例如已开始执行 step、已请求取消）。
		prepare     string
		res         AttemptResult
		want        store.JobState
		inReason    string
		wantResult  bool
		wantOutcome store.Outcome
	}{
		{name: "成功", res: AttemptResult{Outcome: store.OutcomeSucceeded, Manifest: "sha256:r"}, want: store.JobSucceeded, wantResult: true, wantOutcome: store.OutcomeSucceeded},
		{name: "失败带消息", res: AttemptResult{Outcome: store.OutcomeFailed, Message: "boom", Manifest: "sha256:r"}, want: store.JobFailed, inReason: "boom", wantOutcome: store.OutcomeFailed},
		{name: "失败只有退出码", res: AttemptResult{Outcome: store.OutcomeFailed, ExitCode: 3, ErrClass: "user"}, want: store.JobFailed, inReason: "step 退出码 3", wantOutcome: store.OutcomeFailed},
		{name: "超时", res: AttemptResult{Outcome: store.OutcomeTimedOut}, want: store.JobTimedOut, inReason: "超时", wantOutcome: store.OutcomeTimedOut},
		{name: "取消", res: AttemptResult{Outcome: store.OutcomeCancelled}, want: store.JobCancelled, inReason: "已取消", wantOutcome: store.OutcomeCancelled},
		{
			name: "基础设施错误重新排队", res: AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.fetch", Message: "下载失败"},
			want: store.JobPending, inReason: "第 1 次尝试遇到基础设施错误（infra.fetch：下载失败），重新排队", wantOutcome: store.OutcomeInfraError,
		},
		{
			name: "已请求取消时的基础设施错误", prepare: `UPDATE jobs SET cancel_requested=true WHERE id=$1`,
			res: AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.lost"}, want: store.JobCancelled, inReason: "已取消", wantOutcome: store.OutcomeInfraError,
		},
		{
			name: "有副作用且已开始执行 step", opts: jobOpts{effects: true}, prepare: `UPDATE jobs SET started_step=true WHERE id=$1`,
			res: AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.lost"}, want: store.JobFailed, inReason: "不自动重试", wantOutcome: store.OutcomeInfraError,
		},
		{
			name: "有副作用但还在准备环境", opts: jobOpts{effects: true},
			res: AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.prepare"}, want: store.JobPending, inReason: "重新排队", wantOutcome: store.OutcomeInfraError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := e.sub(t)
			run := e.newRun(runOpts{})
			id := e.addJob(run, tt.opts)
			e.advance(run)
			e.claim(id)
			if tt.prepare != "" {
				e.exec(tt.prepare, id)
			}
			e.finish(id, tt.res)
			j := e.wantJobState(id, tt.want)
			if !strings.Contains(deref(j.Reason), tt.inReason) {
				t.Errorf("reason = %q，期望包含 %q", deref(j.Reason), tt.inReason)
			}
			if got := j.ResultManifest != nil; got != tt.wantResult {
				t.Errorf("result_manifest = %q，只有成功时才保存", deref(j.ResultManifest))
			}
			if j.LeaseExpiresAt != nil || (tt.want == store.JobPending && j.StartedStep) {
				t.Errorf("attempt 结束后应清除租约，重新排队时清除 started_step：lease=%v started_step=%v", j.LeaseExpiresAt, j.StartedStep)
			}
			if tt.want.Terminal() == (j.FinishedAt == nil) {
				t.Errorf("finished_at = %v，终态 = %v", j.FinishedAt, tt.want.Terminal())
			}
			as := e.attempts(id)
			if len(as) != 1 || deref(as[0].Outcome) != string(tt.wantOutcome) || deref(as[0].ErrClass) != tt.res.ErrClass {
				t.Errorf("attempt 记录 = %+v，期望 outcome=%s error_class=%q", as, tt.wantOutcome, tt.res.ErrClass)
			}
			e.wantOutbox(jobCheckKey(id))
		})
	}
}

// TestFinishAttempt_InfraRetryLimit：基础设施错误最多重试 infra_retry_max 次（一个 job 最多 3 个 attempt），
// 每个 attempt 按 epoch 各记录一次结果，之后判为 failed。
func TestFinishAttempt_InfraRetryLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	id := e.addJob(run, jobOpts{})
	e.advance(run)
	infra := AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.lost", Message: "失联"}
	for range testInfraRetryMax {
		e.claim(id)
		e.finish(id, infra)
		e.wantJobState(id, store.JobPending)
	}
	e.claim(id)
	e.finish(id, infra)
	j := e.wantJobState(id, store.JobFailed)
	if j.Epoch != testInfraRetryMax+1 || j.AttemptCount != testInfraRetryMax+1 {
		t.Errorf("epoch=%d attempt_count=%d，期望都是 %d", j.Epoch, j.AttemptCount, testInfraRetryMax+1)
	}
	if !strings.Contains(deref(j.Reason), fmt.Sprintf("已重试 %d 次", testInfraRetryMax)) {
		t.Errorf("reason = %q", deref(j.Reason))
	}
	as := e.attempts(id)
	if len(as) != testInfraRetryMax+1 {
		t.Fatalf("应有 %d 个 attempt：%+v", testInfraRetryMax+1, as)
	}
	for i, a := range as {
		if a.Epoch != int64(i+1) || deref(a.Outcome) != string(store.OutcomeInfraError) {
			t.Errorf("第 %d 个 attempt：epoch=%d outcome=%q", i+1, a.Epoch, deref(a.Outcome))
		}
	}
	e.wantRunState(run, store.RunFailed)
}

// TestFinishAttempt_ResultRecordedOnce：每个 epoch 的 attempt 只记录一次结果：已经有结果的 attempt 不会被再次覆盖
// （例如 sweeper 判定租约过期后，旧 epoch 的结果晚到）。重试后新 epoch 的结果记录在新的 attempt 上。
// 拒绝旧 epoch 的提交（STALE_EPOCH）由 runnerapi 在调用 FinishAttempt 之前完成。
func TestFinishAttempt_ResultRecordedOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	id := e.addJob(run, jobOpts{})
	e.advance(run)
	e.claim(id)
	stale := e.job(id) // epoch 1 时的 job（current_attempt_id 指向第 1 个 attempt）
	e.finish(id, AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.lost"})
	e.claim(id)
	// 用 epoch 1 的 attempt 再结束一次：epoch 已前进，返回 ErrStale，第 1 个 attempt 的结果不变
	err := e.db.Tx(e.ctx, func(tx pgx.Tx) error {
		return e.eng.FinishAttempt(e.ctx, tx, stale, AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: "infra.upload", Message: "晚到"}, nil)
	})
	if !errors.Is(err, ErrStale) {
		e.t.Fatalf("晚到的旧 epoch 结果应返回 ErrStale：%v", err)
	}
	e.finish(id, AttemptResult{Outcome: store.OutcomeSucceeded})
	as := e.attempts(id)
	if len(as) != 2 || deref(as[0].Outcome) != string(store.OutcomeInfraError) || deref(as[1].Outcome) != string(store.OutcomeSucceeded) {
		t.Fatalf("attempt 记录 = %+v，期望第 1 个为 infra_error（不被覆盖）、第 2 个为 succeeded", as)
	}
}

func TestWriteActionCache(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const old, fresh = "sha256:old", "sha256:new"
	const oldProducer = 999
	tests := []struct {
		name string
		opts jobOpts
		// existing 是 job 执行期间出现的缓存条目："" 表示没有，"ok" 正常。
		existing    string
		outcome     store.Outcome
		wantFresh   bool // 期望条目为本次结果
		wantMissing bool // 期望没有条目
	}{
		{name: "插入新条目", opts: jobOpts{spec: workflow.Spec{Cache: true}}, outcome: store.OutcomeSucceeded, wantFresh: true},
		{name: "并发重复执行保留旧条目", opts: jobOpts{spec: workflow.Spec{Cache: true}}, existing: "ok", outcome: store.OutcomeSucceeded},
		{name: "强制执行覆盖", opts: jobOpts{spec: workflow.Spec{Cache: true}, force: true}, existing: "ok", outcome: store.OutcomeSucceeded, wantFresh: true},
		{name: "失败不写入", opts: jobOpts{spec: workflow.Spec{Cache: true}}, outcome: store.OutcomeFailed, wantMissing: true},
		{name: "不可缓存不写入", opts: jobOpts{}, outcome: store.OutcomeSucceeded, wantMissing: true},
		{name: "有副作用不写入", opts: jobOpts{spec: workflow.Spec{Cache: true}, effects: true}, outcome: store.OutcomeSucceeded, wantMissing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := e.sub(t)
			tt.opts.input = tt.name // 每个用例的 action key 互不相同
			run := e.newRun(runOpts{})
			id := e.addJob(run, tt.opts)
			e.advance(run)
			e.claim(id)
			key := deref(e.job(id).ActionKey)
			if tt.existing != "" {
				e.exec(`INSERT INTO action_cache (action_key, manifest_digest, producer_job_id, last_hit_at) VALUES ($1,$2,$3,now()-interval '1 day')`,
					key, old, oldProducer)
			}
			e.finish(id, AttemptResult{Outcome: tt.outcome, Manifest: fresh})
			ent := e.cacheEntry(key)
			switch {
			case tt.wantMissing:
				if ent != nil {
					t.Fatalf("不应写入缓存：%+v", ent)
				}
			case tt.wantFresh:
				if ent == nil || ent.Manifest != fresh || ent.Producer != id || ent.Hit {
					t.Fatalf("缓存条目 = %+v，期望本次结果（producer %d）", ent, id)
				}
			default:
				if ent == nil || ent.Manifest != old || ent.Producer != oldProducer || !ent.Hit {
					t.Fatalf("缓存条目 = %+v，期望保留旧条目", ent)
				}
			}
		})
	}
}

// TestFailFast：矩阵变体以 failed 或 timed_out 结束且 fail-fast 时，同一矩阵中尚未结束的变体被取消
// （排队的直接 cancelled，执行中的请求 Runner 取消），cancel_reason 为 fail_fast；其他 job 不受影响。
// fail-fast 的取消不计入 run 的 cancelled 结论。
func TestFailFast(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tests := []struct {
		name     string
		failFast bool
		res      AttemptResult
	}{
		{"fail-fast 失败", true, AttemptResult{Outcome: store.OutcomeFailed, ExitCode: 1}},
		{"fail-fast 超时", true, AttemptResult{Outcome: store.OutcomeTimedOut}},
		{"关闭 fail-fast", false, AttemptResult{Outcome: store.OutcomeFailed, ExitCode: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := e.sub(t)
			run := e.newRun(runOpts{})
			variant := func(osName string) int64 {
				return e.addJob(run, jobOpts{
					name: "test", key: "test{os=" + osName + "}", matrix: map[string]any{"os": osName},
					spec: workflow.Spec{FailFast: tt.failFast},
				})
			}
			v1, v2, v3 := variant("a"), variant("b"), variant("c")
			lint := e.addJob(run, jobOpts{name: "lint"})
			e.advance(run)
			e.claim(v1)
			e.claim(v2)
			e.finish(v1, tt.res)

			e.wantJobState(lint, store.JobPending)
			running, queued := e.job(v2), e.job(v3)
			if !tt.failFast {
				if running.CancelRequested || queued.State != store.JobPending {
					t.Fatalf("关闭 fail-fast 时其他变体不受影响：v2 cancel_requested=%v，v3 %s", running.CancelRequested, queued.State)
				}
				return
			}
			if running.State != store.JobRunning || !running.CancelRequested || deref(running.CancelReason) != string(store.CancelFailFast) ||
				!strings.Contains(deref(running.Reason), "等待 Runner 确认") {
				t.Fatalf("执行中的变体应请求取消：%s cancel_requested=%v cancel_reason=%q reason=%q",
					running.State, running.CancelRequested, deref(running.CancelReason), deref(running.Reason))
			}
			if queued.State != store.JobCancelled || deref(queued.CancelReason) != string(store.CancelFailFast) {
				t.Fatalf("排队的变体应取消：%s cancel_reason=%q", queued.State, deref(queued.CancelReason))
			}
			e.wantOutbox(jobCheckKey(v3))
			// Runner 确认取消、其余 job 成功后，run 的结论是 failure（不是 cancelled）
			e.finish(v2, AttemptResult{Outcome: store.OutcomeCancelled})
			e.succeed(lint, "")
			e.wantRunState(run, store.RunFailed)
		})
	}
}

func TestFailFastOnActionKeyError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	up := e.addJob(run, jobOpts{name: "up"})
	v1 := e.addJob(run, jobOpts{
		name: "test", key: "test{os=a}", matrix: map[string]any{"os": "a"}, needs: []int64{up},
		spec: workflow.Spec{FailFast: true, Fetch: []workflow.FetchRef{{JobKey: "up", Output: "missing", To: "x"}}},
	})
	v2 := e.addJob(run, jobOpts{
		name: "test", key: "test{os=b}", matrix: map[string]any{"os": "b"}, needs: []int64{up},
		spec: workflow.Spec{FailFast: true},
	})
	v3 := e.addJob(run, jobOpts{
		name: "test", key: "test{os=c}", matrix: map[string]any{"os": "c"},
		spec: workflow.Spec{FailFast: true},
	})
	after := e.addJob(run, jobOpts{name: "after", needs: []int64{v2}})
	lint := e.addJob(run, jobOpts{name: "lint"})

	e.advance(run)
	e.claim(v3)
	// up 成功但结果 manifest 不在 CAS 中，v1 计算 action key 时失败并触发矩阵 fail-fast
	e.succeed(up, "sha256:"+strings.Repeat("f", 64))

	if j := e.wantJobState(v1, store.JobFailed); !strings.Contains(deref(j.Reason), "计算 action key 失败") {
		t.Fatalf("v1 失败原因 = %q", deref(j.Reason))
	}
	if j := e.wantJobState(v2, store.JobCancelled); deref(j.CancelReason) != string(store.CancelFailFast) {
		t.Fatalf("waiting 兄弟变体 v2 应立即按 fail_fast 取消：state=%s cancel_reason=%q", j.State, deref(j.CancelReason))
	}
	if j := e.wantJobState(v3, store.JobRunning); !j.CancelRequested || deref(j.CancelReason) != string(store.CancelFailFast) {
		t.Fatalf("running 兄弟变体 v3 应请求 fail_fast 取消：cancel_requested=%v cancel_reason=%q", j.CancelRequested, deref(j.CancelReason))
	}
	e.wantJobState(after, store.JobSkipped)
	e.wantJobState(lint, store.JobPending)
}

// TestCancelRun：取消 run 的当前运行。等待中和排队中的 job 直接 cancelled；执行中的 job 请求 Runner 取消；
// 执行中的发布 job 不取消（PLAN #13.4）；已结束的 job 不变。所有 job 结束后 run 的结论为 cancelled。
func TestCancelRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	done := e.addJob(run, jobOpts{name: "done"})
	running := e.addJob(run, jobOpts{name: "running"})
	pending := e.addJob(run, jobOpts{name: "pending"})
	waiting := e.addJob(run, jobOpts{name: "waiting", needs: []int64{running}})
	pub := e.addJob(run, jobOpts{name: "publish", kind: workflow.JobKindPublish})
	e.advance(run)
	e.succeed(done, "")
	e.claim(running)
	e.claim(pub)

	cancel := func() {
		t.Helper()
		e.tx(func(tx pgx.Tx) error { return e.eng.CancelRun(e.ctx, tx, run, store.CancelByUser) })
	}
	cancel()
	for _, id := range []int64{pending, waiting} {
		j := e.wantJobState(id, store.JobCancelled)
		if deref(j.CancelReason) != string(store.CancelByUser) || deref(j.Reason) != "已取消" || j.FinishedAt == nil {
			t.Errorf("job %s：cancel_reason=%q reason=%q finished_at=%v", j.JobKey, deref(j.CancelReason), deref(j.Reason), j.FinishedAt)
		}
		e.wantOutbox(jobCheckKey(id))
	}
	if j := e.wantJobState(running, store.JobRunning); !j.CancelRequested || deref(j.Reason) != "已取消（等待 Runner 确认）" {
		t.Errorf("执行中的 job 应请求取消：cancel_requested=%v reason=%q", j.CancelRequested, deref(j.Reason))
	}
	// 运行中的发布 job 也允许取消：设置 cancel_requested，阶段 A 检查、阶段 B 不再中断（PLAN #13.4）
	if j := e.wantJobState(pub, store.JobRunning); !j.CancelRequested || !strings.HasPrefix(deref(j.Reason), "已取消（等待") {
		t.Errorf("执行中的发布 job 应请求取消：cancel_requested=%v reason=%q", j.CancelRequested, deref(j.Reason))
	}
	e.wantJobState(done, store.JobSucceeded)
	e.wantRunState(run, store.RunActive)

	// 再次取消：已请求取消的 job 不重复处理
	e.exec(`UPDATE jobs SET reason='标记' WHERE id=$1`, running)
	cancel()
	if j := e.job(running); deref(j.Reason) != "标记" {
		t.Errorf("已请求取消的 job 不应被再次修改：reason=%q", deref(j.Reason))
	}

	e.finish(running, AttemptResult{Outcome: store.OutcomeCancelled})
	e.wantRunState(run, store.RunActive) // 发布 job 还在执行
	e.finish(pub, AttemptResult{Outcome: store.OutcomeSucceeded})
	e.wantRunState(run, store.RunCancelled)
	e.wantOutbox(runCheckKey(run, 0))

	// 已结束的 run 取消时不做任何事
	cancel()
	e.wantRunState(run, store.RunCancelled)
}

// TestCancelRun_PublishStageB：运行中的发布 job 只在阶段 A 可以取消；已经进入阶段 B（commit_started_at 非空）
// 的发布不可取消，重启续做时继续完成剩余目标（PLAN #13.4）。
func TestCancelRun_PublishStageB(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	stageA := e.addJob(run, jobOpts{name: "publish-a", kind: workflow.JobKindPublish})
	stageB := e.addJob(run, jobOpts{name: "publish-b", kind: workflow.JobKindPublish})
	e.advance(run)
	e.claim(stageA)
	e.claim(stageB)
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag) VALUES ($1,$2,$3,'tester/app','v1.0.0')`,
		stageA, run, testRepoID)
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at)
		VALUES ($1,$2,$3,'tester/app','v1.0.1', now())`, stageB, run, testRepoID)
	before := deref(e.job(stageB).Reason)

	e.tx(func(tx pgx.Tx) error { return e.eng.CancelRun(e.ctx, tx, run, store.CancelByUser) })

	if j := e.job(stageA); !j.CancelRequested || deref(j.Reason) != "已取消（等待 Runner 确认）" {
		t.Errorf("阶段 A 的发布 job 应请求取消：cancel_requested=%v reason=%q", j.CancelRequested, deref(j.Reason))
	}
	if j := e.job(stageB); j.CancelRequested || j.State != store.JobRunning || deref(j.Reason) != before {
		t.Errorf("阶段 B 的发布 job 不可取消：cancel_requested=%v state=%s reason=%q（之前 %q）",
			j.CancelRequested, j.State, deref(j.Reason), before)
	}

	e.finish(stageA, AttemptResult{Outcome: store.OutcomeCancelled})
	e.finish(stageB, AttemptResult{Outcome: store.OutcomeSucceeded})
	e.wantRunState(run, store.RunCancelled)
}

// TestCancelRun_QueuedRun：并发组中排队的 run 被取消时直接结束，它的 job 全部 cancelled。
func TestCancelRun_QueuedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{state: store.RunQueued, concurrency: "g"})
	a := e.addJob(run, jobOpts{name: "a"})
	b := e.addJob(run, jobOpts{name: "b", needs: []int64{a}})
	e.tx(func(tx pgx.Tx) error { return e.eng.CancelRun(e.ctx, tx, run, store.CancelByConcurrency) })
	for _, id := range []int64{a, b} {
		if j := e.wantJobState(id, store.JobCancelled); deref(j.CancelReason) != string(store.CancelByConcurrency) {
			t.Errorf("cancel_reason = %q", deref(j.CancelReason))
		}
	}
	e.wantRunState(run, store.RunCancelled)
}

// TestCancelRun_NotFound：run 不存在时返回错误。
func TestCancelRun_NotFound(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	err := e.db.Tx(e.ctx, func(tx pgx.Tx) error { return e.eng.CancelRun(e.ctx, tx, 12345, store.CancelByUser) })
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("CancelRun 不存在的 run：%v，期望包装 pgx.ErrNoRows", err)
	}
}

func TestFinishAttempt_ExecutionProfile(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	run := e.newRun(runOpts{})
	withProf := e.addJob(run, jobOpts{name: "with-profile"})
	legacy := e.addJob(run, jobOpts{name: "legacy-runner"})
	e.advance(run)

	e.claim(withProf)
	wantCache := map[string]bool{"go": true, "pnpm": false, "sccache": true}
	e.finish(withProf, AttemptResult{
		Outcome:         store.OutcomeFailed,
		ExitCode:        137,
		Message:         "进程被 OOM 终止",
		PrepareMS:       1250,
		StepMS:          58400,
		UploadMS:        640,
		PeakMemoryBytes: 2 * 1024 * 1024 * 1024,
		OOMKilled:       true,
		CacheHits:       wantCache,
	})

	e.claim(legacy)
	e.finish(legacy, AttemptResult{Outcome: store.OutcomeSucceeded})

	as, err := cistore.AttemptsByJob(e.ctx, e.db, withProf)
	if err != nil || len(as) != 1 {
		t.Fatalf("AttemptsByJob(withProf) 异常：as=%+v err=%v", as, err)
	}
	p := as[0]
	if p.PrepareMS == nil || *p.PrepareMS != 1250 ||
		p.StepMS == nil || *p.StepMS != 58400 ||
		p.UploadMS == nil || *p.UploadMS != 640 ||
		p.PeakMemoryBytes == nil || *p.PeakMemoryBytes != 2*1024*1024*1024 ||
		!p.OOMKilled ||
		len(p.CacheHits) != len(wantCache) || !p.CacheHits["go"] || p.CacheHits["pnpm"] || !p.CacheHits["sccache"] {
		t.Fatalf("写入的 attempt 画像与读回不符：%+v", p)
	}

	las, err := cistore.AttemptsByJob(e.ctx, e.db, legacy)
	if err != nil || len(las) != 1 {
		t.Fatalf("AttemptsByJob(legacy) 异常：as=%+v err=%v", las, err)
	}
	l := las[0]
	if l.PrepareMS != nil || l.StepMS != nil || l.UploadMS != nil || l.PeakMemoryBytes != nil || l.OOMKilled || l.CacheHits != nil {
		t.Fatalf("零值画像应以 NULL 写入以兼容老 Runner：%+v", l)
	}
}
