package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// TestDispatchSubmits：派发把 pending job 预留到池并提交一次；提交带着能通过校验的 token、Server 地址和 job 时限加余量，
// 之后 attempt 处于 queued、记下平台标识、没有本地租约。
func TestDispatchSubmits(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("提交了 %d 次，期望 1 次", n)
	}
	s, sub := h.job(id), h.prov.submits[0]
	if s.State != store.JobRunning || s.Phase != string(cistore.PhaseQueued) || s.ExternalID != "b-"+s.tag() {
		t.Fatalf("job = %+v", s)
	}
	if s.Lease != nil || s.Started != nil {
		t.Fatalf("已提交的托管 attempt 不应有租约，也还没有开始：lease=%v started=%v", s.Lease, s.Started)
	}
	if sub.Tag != s.tag() || sub.ServerURL != testPublicURL || !h.tokenValid(sub.Token) {
		t.Fatalf("提交 = %+v", sub)
	}
	if want := testJobMinutes*time.Minute + defaultTimeoutMargin; sub.Timeout != want {
		t.Fatalf("时限 = %s，期望 %s", sub.Timeout, want)
	}
	// 再派发一次不会重复提交
	h.dispatch()
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("重复派发后提交了 %d 次", n)
	}
}

// TestSubmitUnknownIsNotResubmitted：提交结果不明（平台其实创建了）时不重新提交，Server 重启后也不；对账按标记找到后接上。
func TestSubmitUnknownIsNotResubmitted(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.prov.submitErr, h.prov.created = errors.New("连接中断"), true
	h.dispatch()
	if s := h.job(id); s.State != store.JobRunning || s.Phase != string(cistore.PhaseUnknown) || s.ExternalID != "" {
		t.Fatalf("结果不明之后 job = %+v", s)
	}

	h.prov.submitErr = nil
	h.restart()
	h.dispatch()
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("结果不明之后又提交了：共 %d 次", n)
	}

	h.reconcile()
	if s := h.job(id); s.Phase != string(cistore.PhaseQueued) || s.ExternalID != "b-"+s.tag() {
		t.Fatalf("对账之后 job = %+v", s)
	}
}

// TestUnknownAbsentRequeuesAfterWindow：提交结果不明、平台上查不到时，在一致性窗口内不动；窗口过后先作废 token 再重排。
func TestUnknownAbsentRequeuesAfterWindow(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob(withEffects)
	h.prov.submitErr = errors.New("超时")
	h.dispatch()
	token := h.prov.submits[0].Token

	h.reconcile()
	if s := h.job(id); s.Phase != string(cistore.PhaseUnknown) || s.Outcome != "" || !h.tokenValid(token) {
		t.Fatalf("窗口内不应结束：%+v", s)
	}

	h.submittedAgo(id, testAbsentAfter+time.Second)
	h.prov.submitErr = nil
	// 池仍可用：重排之后的派发属于另一次 attempt，这里只看对账的结果
	h.reconcile()
	s := h.job(id)
	if s.State != store.JobPending || s.Outcome != string(store.OutcomeInfraError) || s.ErrClass != errClassAbsent {
		t.Fatalf("窗口之后 job = %+v", s)
	}
	if h.tokenValid(token) {
		t.Fatal("确认不存在之后 token 仍然有效：之后冒出来的执行还能交回结果")
	}
}

// TestHiddenThenVisible：按标记暂时查不到（平台的列表还没有收敛）不算不存在；之后查到就接上，不会重排出第二次执行。
func TestHiddenThenVisible(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.prov.submitErr, h.prov.created, h.prov.hidden = errors.New("连接中断"), true, true
	h.dispatch()
	h.reconcile()
	if s := h.job(id); s.Phase != string(cistore.PhaseUnknown) || s.Attempts != 1 {
		t.Fatalf("查不到时 job = %+v", s)
	}
	h.prov.hidden = false
	h.reconcile()
	if s := h.job(id); s.Phase != string(cistore.PhaseQueued) || s.Attempts != 1 {
		t.Fatalf("查到之后 job = %+v", s)
	}
}

// TestStartedAttemptIsNotAbsent：提交结果不明、按标记一直查不到，但一次性 Runner 已经带着 token 来取过任务——执行确实存在。
// 对账不把它当作"不存在"而作废重排（包括它在对账读完列表之后才来取任务的情形）；在平台上排队的时间也不算执行时间：
// 排了很久才开始的执行不会一开始就被判超时。从开始执行算起超过 job 时限加余量仍没有结果，才按丢失结束。
func TestStartedAttemptIsNotAbsent(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.prov.submitErr, h.prov.created, h.prov.hidden = errors.New("连接中断"), true, true
	h.dispatch()
	token := h.prov.submits[0].Token
	// 在平台上排队的时间已经超过 job 的时限加余量，这时才开始执行
	limit := testJobMinutes*time.Minute + defaultTimeoutMargin
	h.submittedAgo(id, limit+5*time.Minute)
	startErr := make(chan error, 1)
	var startOnce sync.Once
	h.prov.onObserve = func() {
		startOnce.Do(func() {
			startErr <- h.startErr(id)
		})
	}
	h.reconcile()
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("Observe 回调没有触发模拟开始执行")
	}
	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning || got.Outcome != "" || got.Attempts != 1 || !h.tokenValid(token) {
		t.Fatalf("刚开始执行的 attempt 被结束了：%+v", got)
	}

	h.exec(`UPDATE attempts SET exec_started_at=now() - make_interval(secs => $2) WHERE id=$1`, h.job(id).AttemptID, (limit - time.Minute).Seconds())
	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning || got.Outcome != "" {
		t.Fatalf("执行时限之内被结束了：%+v", got)
	}

	h.exec(`UPDATE attempts SET exec_started_at=now() - make_interval(secs => $2) WHERE id=$1`, h.job(id).AttemptID, (limit + time.Second).Seconds())
	h.exec(`UPDATE ci_managed_pools SET enabled=false`)
	h.reconcile()
	if got := h.job(id); got.State != store.JobPending || got.ErrClass != errClassLost || h.tokenValid(token) {
		t.Fatalf("执行超过时限之后 job = %+v，期望按丢失结束并重排", got)
	}
}

// TestVanishedByID：平台按标识也查不到一次执行。还没有被取走任务的直接按丢失结束、重排；已经取走任务的不因为查不到就结束。
func TestVanishedByID(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	idle, busy := h.addJob(), h.addJob()
	h.dispatch()
	h.start(busy)
	for _, id := range []int64{idle, busy} {
		h.submittedAgo(id, testAbsentAfter+time.Second)
	}
	h.prov.mu.Lock()
	clear(h.prov.builds)
	h.prov.mu.Unlock()
	h.exec(`UPDATE ci_managed_pools SET enabled=false`)
	h.reconcile()
	if got := h.job(idle); got.State != store.JobPending || got.ErrClass != errClassLost || got.HasToken {
		t.Fatalf("没有取走任务的 job = %+v，期望按丢失结束并重排", got)
	}
	if got := h.job(busy); got.State != store.JobRunning || got.Outcome != "" || !got.HasToken {
		t.Fatalf("已经取走任务的 job 被结束了：%+v", got)
	}
}

// TestRejectedPausesPool：平台明确拒绝时 job 回到队列（平台上没有执行过，有副作用的 job 也可以重排）、token 作废、池暂停；
// 暂停期间不再向它提交。
func TestRejectedPausesPool(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	first, second := h.addJob(withEffects), h.addJob()
	h.prov.submitErr = &RejectedError{Err: errors.New("403 权限不足")}
	h.dispatch()

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("被拒绝之后还在提交：共 %d 次", n)
	}
	s := h.job(first)
	if s.State != store.JobPending || s.ErrClass != errClassRejected || !strings.Contains(s.Reason, "403 权限不足") {
		t.Fatalf("被拒绝的 job = %+v", s)
	}
	if h.tokenValid(h.prov.submits[0].Token) {
		t.Fatal("被拒绝之后 token 仍然有效")
	}
	pools, err := h.svc.Pools(h.ctx)
	if err != nil || len(pools) != 1 || !strings.Contains(pools[0].Unavailable, "403 权限不足") {
		t.Fatalf("池的快照 = %+v，err=%v", pools, err)
	}

	h.prov.submitErr = nil
	h.dispatch()
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("暂停期间又提交了：共 %d 次", n)
	}
	// 第二个 job 的预留没有提交，到期后由 sweeper 撤销；这里只确认它没有越过预留
	var phase string
	if err := h.db.QueryRow(h.ctx, `SELECT coalesce((SELECT a.phase FROM attempts a WHERE a.job_id=$1), '')`, second).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "" && phase != string(cistore.PhaseReserved) {
		t.Fatalf("第二个 job 的 attempt 处于 %s", phase)
	}

	h.exec(`UPDATE ci_managed_pools SET paused_until=now() - interval '1 second'`)
	h.dispatch()
	if n := h.prov.submitCount(); n < 2 {
		t.Fatal("暂停到期之后没有恢复提交")
	}
}

// TestEndedWithoutResult：平台上已经结束而没有交回结果的执行，按结束方式和是否执行过处理。
func TestEndedWithoutResult(t *testing.T) {
	tests := []struct {
		name    string
		effects bool
		started bool
		cancel  bool
		end     End
		state   store.JobState
		outcome store.Outcome
		class   string
	}{
		{"执行过后退出", false, true, false, EndExited, store.JobPending, store.OutcomeInfraError, errClassLost},
		{"有副作用、执行过后退出：不自动重试", true, true, false, EndExited, store.JobFailed, store.OutcomeInfraError, errClassLost},
		{"有副作用、还没开始就结束：可以重排", true, false, false, EndFailed, store.JobPending, store.OutcomeInfraError, errClassLost},
		{"平台判定超时", false, true, false, EndTimedOut, store.JobTimedOut, store.OutcomeTimedOut, errClassTimeout},
		{"请求过的取消", false, true, true, EndCancelled, store.JobCancelled, store.OutcomeCancelled, ""},
		{"取消后一次性 Runner 直接退出", false, false, true, EndExited, store.JobCancelled, store.OutcomeCancelled, ""},
		{"没有请求过的取消", false, true, false, EndCancelled, store.JobPending, store.OutcomeInfraError, errClassLost},
		{"有副作用、排队过期：没有执行过", true, false, false, EndExpired, store.JobPending, store.OutcomeInfraError, errClassExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.savePool()
			var opts []func(*workflow.Spec)
			if tt.effects {
				opts = append(opts, withEffects)
			}
			id := h.addJob(opts...)
			h.dispatch()
			s := h.job(id)
			if tt.started {
				h.start(id)
			}
			if tt.cancel {
				h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
			}
			h.prov.set(s.tag(), Observation{State: StateEnded, End: tt.end, Detail: "平台的说明"})
			// 结束之后池不再接它（避免重排的 job 立即被再次派发，干扰断言）
			h.exec(`UPDATE ci_managed_pools SET enabled=false`)
			h.reconcile()

			got := h.job(id)
			if got.State != tt.state || got.Outcome != string(tt.outcome) || got.ErrClass != tt.class || got.AttemptID != s.AttemptID {
				t.Fatalf("job = %+v，期望 state=%s outcome=%s class=%s", got, tt.state, tt.outcome, tt.class)
			}
			if got.HasToken {
				t.Fatal("结束之后 token 没有作废")
			}
		})
	}
}

// TestStartDuringObserveCountsAsRan：对账读到 attempt 还在排队，平台答复之前一次性 Runner 取走了任务；平台随后答复已结束。
// 是否执行过按结束时的事实判断，不按对账开始时读到的阶段：有副作用的 job 不自动重试。
func TestStartDuringObserveCountsAsRan(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob(withEffects)
	h.dispatch()
	s := h.job(id)
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndFailed})
	startErr := make(chan error, 1)
	h.prov.onObserve = func() { startErr <- h.startErr(id) }
	h.exec(`UPDATE ci_managed_pools SET enabled=false`)
	h.reconcile()
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("Observe 回调没有触发模拟开始执行")
	}
	if got := h.job(id); got.State != store.JobFailed || got.AttemptID != s.AttemptID || !strings.Contains(got.Reason, "不自动重试") {
		t.Fatalf("job = %+v，期望 failed（不自动重试）", got)
	}
}

// TestCancelReachesPlatform：取消传给平台（还在平台上排队的执行没有一次性 Runner 可以通知）。
func TestCancelReachesPlatform(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	s := h.job(id)
	h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
	h.reconcile()
	if len(h.prov.cancels) != 1 || h.prov.cancels[0] != s.ExternalID {
		t.Fatalf("取消 = %v，期望 [%s]", h.prov.cancels, s.ExternalID)
	}
	if got := h.job(id); got.State != store.JobRunning {
		t.Fatalf("平台确认之前 job 不应结束：%+v", got)
	}
}

// TestCancelErrorStillObserves：平台取消调用失败时不跳过状态查询——平台已结束时正常收尾并释放槽位，仍在运行时保留取消并在下一轮重试。
func TestCancelErrorStillObserves(t *testing.T) {
	t.Run("平台已结束仍可收敛", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		id := h.addJob()
		h.dispatch()
		s := h.job(id)
		h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
		h.prov.cancelErr = errors.New("503 service unavailable")
		h.prov.set(s.tag(), Observation{State: StateEnded, End: EndCancelled})

		h.reconcile()
		got := h.job(id)
		if got.State != store.JobCancelled || got.Outcome != string(store.OutcomeCancelled) || got.HasToken {
			t.Fatalf("job = %+v，期望 cancelled 且作废 token", got)
		}
		if h.prov.observes != 1 {
			t.Fatalf("observes = %d，期望 1", h.prov.observes)
		}
	})

	t.Run("平台仍在运行时继续重试取消", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		id := h.addJob()
		h.dispatch()
		h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
		h.prov.cancelErr = errors.New("503 service unavailable")

		h.reconcile()
		h.reconcile()
		if got := h.job(id); got.State != store.JobRunning {
			t.Fatalf("仍在运行时 job 不应结束：%+v", got)
		}
		if h.prov.observes != 2 || len(h.prov.cancels) != 2 {
			t.Fatalf("observes=%d cancels=%d，期望均为 2", h.prov.observes, len(h.prov.cancels))
		}
	})
}

// TestStaleSubmittingBecomesUnknown：Server 在提交途中重启、结果没有记下时，超过提交时限的 submitting 按结果不明对账，不重新提交。
func TestStaleSubmittingBecomesUnknown(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	s := h.job(id)
	h.exec(`UPDATE attempts SET phase='submitting', external_id=NULL WHERE id=$1`, s.AttemptID)

	h.reconcile()
	if got := h.job(id); got.Phase != string(cistore.PhaseSubmitting) {
		t.Fatalf("提交时限之内不应处理：%+v", got)
	}
	h.submittedAgo(id, defaultSubmitTimeout+recordTimeout+time.Second)
	h.restart()
	h.dispatch()

	// 先让 Observe 失败，验证超时的 submitting 已在数据库中落库为 unknown 且未重提
	h.prov.observeErr = errors.New("503 临时不可用")
	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseUnknown) || got.Outcome != "" || h.prov.submitCount() != 1 {
		t.Fatalf("超时后应已落库为 unknown 且不重提：job = %+v，提交 %d 次", got, h.prov.submitCount())
	}

	h.prov.observeErr = nil
	h.reconcile()
	got := h.job(id)
	if got.Phase != string(cistore.PhaseQueued) || got.ExternalID != s.ExternalID || h.prov.submitCount() != 1 {
		t.Fatalf("job = %+v，提交 %d 次", got, h.prov.submitCount())
	}
}

// TestFinishedAttemptIsLeftAlone：已经交回结果的 attempt 不再对账。
func TestFinishedAttemptIsLeftAlone(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	h.start(id)
	s := h.job(id)
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(h.ctx, tx, id)
		if err != nil {
			return err
		}
		j, err := cistore.GetJob(h.ctx, tx, id, true)
		if err != nil {
			return err
		}
		return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{Outcome: store.OutcomeFailed, ExitCode: 1}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndExited})
	h.reconcile()
	if got := h.job(id); got.State != store.JobFailed || got.Outcome != string(store.OutcomeFailed) || h.prov.observes != 0 || got.HasToken {
		t.Fatalf("job = %+v，观察了 %d 次；交回结果之后 token 应已作废", got, h.prov.observes)
	}
}

// TestBudgetExhausted：本月用量达到预算后池不再接 job；用量只算一次性 Runner 实际执行的时间。
func TestBudgetExhausted(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) { p.MonthlyMinutes = 10 })
	first := h.addJob()
	h.dispatch()
	h.start(first)
	s := h.job(first)
	// 用明确位于本月 UTC 月初之后的已结束时长，避免 UTC 月初前几分钟测试波动
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndTimedOut})
	h.reconcile()
	h.exec(`UPDATE attempts SET exec_started_at = date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
		finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '9 minutes' WHERE id=$1`, s.AttemptID)

	second := h.addJob()
	h.dispatch()
	if n := h.prov.submitCount(); n != 2 {
		t.Fatalf("预算没用完时提交了 %d 次，期望 2 次", n)
	}
	// 第二个只是提交了、还没开始执行：不计用量
	h.exec(`UPDATE attempts SET finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '11 minutes' WHERE id=$1`, s.AttemptID)
	third := h.addJob()
	h.dispatch()
	if n := h.prov.submitCount(); n != 2 {
		t.Fatalf("预算用完之后提交了 %d 次", n)
	}
	pools, err := h.svc.Pools(h.ctx)
	if err != nil || !strings.Contains(pools[0].Unavailable, "预算已用完") {
		t.Fatalf("池的快照 = %+v，err=%v", pools, err)
	}
	if s := h.job(second); s.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("已经提交的不受影响：%+v", s)
	}
	var attempts int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM attempts WHERE job_id=$1`, third).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("预算用完之后仍然预留了：%d，err=%v", attempts, err)
	}
}

// TestBudgetMonthBoundary：跨 UTC 月界的执行按与本月的交集计用量；完全在上月的执行不计入本月。
func TestBudgetMonthBoundary(t *testing.T) {
	t.Run("上月结束不计入、跨月结束按本月部分计入", func(t *testing.T) {
		h := newHarness(t)
		h.savePool(func(p *Pool) { p.MonthlyMinutes = 5 })

		prevOnly := h.addJob()
		h.dispatch()
		h.start(prevOnly)
		sPrev := h.job(prevOnly)
		h.prov.set(sPrev.tag(), Observation{State: StateEnded, End: EndTimedOut})
		h.reconcile()
		h.exec(`UPDATE attempts SET
			exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') - interval '20 minutes',
			finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') - interval '1 minute'
			WHERE id=$1`, sPrev.AttemptID)

		p, err := GetPool(h.ctx, h.db, testPool)
		if err != nil || p.UsedSeconds != 0 || h.svc.Status(h.ctx, p) != "" {
			t.Fatalf("上月结束不应计入本月：used=%v status=%q err=%v", p.UsedSeconds, h.svc.Status(h.ctx, p), err)
		}

		cross := h.addJob()
		h.dispatch()
		h.start(cross)
		sCross := h.job(cross)
		h.prov.set(sCross.tag(), Observation{State: StateEnded, End: EndTimedOut})
		h.reconcile()
		h.exec(`UPDATE attempts SET
			exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') - interval '1 minute',
			finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '6 minutes'
			WHERE id=$1`, sCross.AttemptID)

		p, err = GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(p.UsedSeconds-360) > 1e-6 {
			t.Fatalf("跨月执行本月用量 = %v，期望 360", p.UsedSeconds)
		}
		if status := h.svc.Status(h.ctx, p); !strings.Contains(status, "预算已用完") {
			t.Fatalf("超出预算后状态 = %q，期望包含预算已用完", status)
		}
	})

	t.Run("上月开始且仍在运行只计本月经过的时间", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		running := h.addJob()
		h.dispatch()
		h.start(running)
		h.exec(`UPDATE attempts SET
			exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') - interval '2 hours'
			WHERE id=$1`, h.job(running).AttemptID)

		var want float64
		if err := h.db.QueryRow(h.ctx, `SELECT extract(epoch FROM now() - (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'))::float8`).Scan(&want); err != nil {
			t.Fatal(err)
		}
		p, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(p.UsedSeconds-want) > 5 {
			t.Fatalf("跨月运行中用量 = %v，期望接近本月已经过秒数 %v", p.UsedSeconds, want)
		}
	})
}

// TestSaveValidates：保存时校验与 Provider 无关的字段，并把配置交给 Provider 校验。
func TestSaveValidates(t *testing.T) {
	h := newHarness(t)
	tests := []struct {
		name string
		opt  func(*Pool)
		want string
	}{
		{"key", func(p *Pool) { p.Key = "Cloud_1" }, "key"},
		{"非 linux 平台", func(p *Pool) { p.Platforms = []string{"darwin/arm64"} }, "不是 linux 平台"},
		{"没有平台", func(p *Pool) { p.Platforms = nil }, "至少要有一个平台"},
		{"能力", func(p *Pool) { p.Capabilities = []string{"signing"} }, "不认识的能力"},
		{"并发上限", func(p *Pool) { p.MaxConcurrent = 0 }, "并发上限"},
		{"规格", func(p *Pool) { p.PerJob.CPU = 0 }, "CPU 和内存"},
		{"CPU 不是数", func(p *Pool) { p.PerJob.CPU = math.NaN() }, "CPU 和内存"},
		{"CPU 无穷大", func(p *Pool) { p.PerJob.CPU = math.Inf(1) }, "CPU 和内存"},
		{"内存为负", func(p *Pool) { p.PerJob.Memory = -1 }, "CPU 和内存"},
		{"预算为负", func(p *Pool) { p.MonthlyMinutes = -1 }, "每月分钟数"},
		{"Provider", func(p *Pool) { p.Provider = "nope" }, "不支持 Provider"},
		{"Provider 拒绝配置", func(p *Pool) { p.Config = []byte(`{"bad":true}`) }, "配置被 Provider 拒绝"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := h.svc.Save(h.ctx, pool(tt.opt), []byte("credential"))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v，期望包含 %q 的 ErrInvalid", err, tt.want)
			}
		})
	}
	if list, err := ListPools(h.ctx, h.db); err != nil || len(list) != 0 {
		t.Fatalf("无效的配置被保存了：%v，err=%v", list, err)
	}

	h.prov.platforms = []string{"linux/amd64"}
	for _, pls := range [][]string{{"linux/arm64"}, {"linux/amd64", "linux/arm64"}} {
		err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Platforms = pls }), []byte("credential"))
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "linux/amd64") || !strings.Contains(err.Error(), "linux/arm64") {
			t.Fatalf("平台 %v：err = %v，期望拒绝 linux/arm64 并提示 linux/amd64", pls, err)
		}
	}
}

// TestCredentialLifecycle：新建必须给凭据；更新时不给则保留；凭据绑定池的 key，不能挪到别的池上解开。
func TestCredentialLifecycle(t *testing.T) {
	h := newHarness(t)
	if err := h.svc.Save(h.ctx, pool(), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("没有凭据的新建：err = %v", err)
	}
	h.savePool()
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 5 }), nil); err != nil {
		t.Fatalf("不带凭据的更新：%v", err)
	}
	got, err := credential(h.ctx, h.db, testMasterKey, testPool)
	if err != nil || string(got) != "credential" {
		t.Fatalf("凭据 = %q，err=%v", got, err)
	}
	p, err := GetPool(h.ctx, h.db, testPool)
	if err != nil || p.MaxConcurrent != 5 {
		t.Fatalf("池 = %+v，err=%v", p, err)
	}

	h.exec(`INSERT INTO ci_managed_pools (key, provider, platforms, cpu, memory_bytes, max_concurrent, config, ciphertext, wrapped_dek)
		SELECT 'other', provider, platforms, cpu, memory_bytes, max_concurrent, config, ciphertext, wrapped_dek FROM ci_managed_pools WHERE key=$1`, testPool)
	if _, err := credential(h.ctx, h.db, testMasterKey, "other"); err == nil {
		t.Fatal("挪到别的池上的凭据被解开了")
	}
}

// TestUpdateRefusedWhileInFlight：池有已经提交、还没结束的执行时，不能改 Provider、配置和凭据——对账要用提交时的那一份去平台上
// 找它们；停用、并发上限这些可以改，原样再给一遍的凭据不算更换。执行结束之后都可以改。
func TestUpdateRefusedWhileInFlight(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	h.start(id)
	h.submittedAgo(id, testAbsentAfter+time.Second)

	for name, tc := range map[string]struct {
		opt  func(*Pool)
		cred []byte
	}{
		"配置":       {func(p *Pool) { p.Config = []byte(`{"project":"next"}`) }, nil},
		"Provider": {func(p *Pool) { p.Provider = "other" }, nil},
		"凭据":       {func(*Pool) {}, []byte("another credential")},
	} {
		if err := h.svc.Save(h.ctx, pool(tc.opt), tc.cred); !errors.Is(err, ErrInUse) {
			t.Errorf("在途时改%s：err = %v，期望 ErrInUse", name, err)
		}
	}
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Enabled, p.MaxConcurrent = false, 7 }), []byte("credential")); err != nil {
		t.Fatalf("在途时停用并改并发上限（凭据原样）：%v", err)
	}
	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning || got.Outcome != "" || !got.HasToken {
		t.Fatalf("被拒绝的修改影响了在途的执行：%+v", got)
	}

	h.prov.set(h.job(id).tag(), Observation{State: StateEnded, End: EndExited})
	h.reconcile()
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Config = []byte(`{"project":"next"}`) }), []byte("another credential")); err != nil {
		t.Fatalf("执行结束之后修改：%v", err)
	}
}

// TestSubmitUsesPoolConfigUnderLock：派发读了池的快照之后、写提交意图之前，池的配置被改到另一个项目（此时还没有已提交的
// 执行，保存合法）。提交必须用改过的配置，之后对账才找得到它：不会把执行发到旧项目、再在新项目查不到而重排出第二次执行。
func TestSubmitUsesPoolConfigUnderLock(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	pools, err := ListPools(h.ctx, h.db)
	if err != nil || len(pools) != 1 {
		t.Fatalf("池 = %v，err=%v", pools, err)
	}
	snapshot := pools[0]
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Config = []byte(`{"project":"` + testNextProject + `"}`) }), nil); err != nil {
		t.Fatalf("没有已提交的执行时改配置：%v", err)
	}
	if _, err := h.svc.dispatchPool(h.ctx, snapshot); err != nil {
		t.Fatalf("用旧快照派发：%v", err)
	}
	if old, next := h.prov.submitCount(), h.next.submitCount(); old != 0 || next != 1 {
		t.Fatalf("提交到旧项目 %d 次、新项目 %d 次，期望 0、1", old, next)
	}

	h.submittedAgo(id, testAbsentAfter+time.Second)
	h.reconcile()
	h.dispatch()
	got := h.job(id)
	if got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) || got.Attempts != 1 || !got.HasToken {
		t.Fatalf("对账之后 job = %+v，期望仍在原来的 attempt 上排队", got)
	}
	if old, next := h.prov.submitCount(), h.next.submitCount(); old != 0 || next != 1 {
		t.Fatalf("对账之后提交到旧项目 %d 次、新项目 %d 次", old, next)
	}
}

// TestSubmitRechecksPool：job 已经预留到池上、还没提交时池变了。提交前按变了之后的配置复核：池停用、删除，或者 job 不再
// 放得下（规格缩小、换了平台、去掉了它需要的能力）时不提交，撤销预留，job 回到队列（不算一次尝试）。
func TestSubmitRechecksPool(t *testing.T) {
	big := func(s *workflow.Spec) { s.CPU = 8 }
	tests := []struct {
		name   string
		job    func(*workflow.Spec)
		change func(h *harness)
	}{
		{"停用", big, func(h *harness) { h.exec(`UPDATE ci_managed_pools SET enabled=false`) }},
		{"删除", big, func(h *harness) { h.exec(`DELETE FROM ci_managed_pools`) }},
		{"规格缩小", big, func(h *harness) { h.resave(func(p *Pool) { p.PerJob.CPU = 2 }) }},
		{"换了平台", big, func(h *harness) { h.resave(func(p *Pool) { p.Platforms = []string{"linux/arm64"} }) }},
		{"去掉了需要的能力", withEffects, func(h *harness) { h.resave(func(p *Pool) { p.Capabilities = []string{scheduler.CapServices} }) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.savePool(func(p *Pool) { p.PerJob.CPU = 8 })
			id := h.addJob(tt.job)
			pools, err := ListPools(h.ctx, h.db)
			if err != nil || len(pools) != 1 {
				t.Fatalf("池 = %v，err=%v", pools, err)
			}
			res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
			if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != id {
				t.Fatalf("预留：%+v，err=%v", res, err)
			}
			tt.change(h)
			if _, err := h.svc.dispatchPool(h.ctx, pools[0]); err != nil {
				t.Fatalf("派发：%v", err)
			}
			if old, next := h.prov.submitCount(), h.next.submitCount(); old+next != 0 {
				t.Fatalf("池变了之后仍然提交了：%d 次", old+next)
			}
			got := h.job(id)
			if got.State != store.JobPending || got.ErrClass != engine.ErrClassReleased || got.HasToken {
				t.Fatalf("job = %+v，期望预留被撤销、回到队列", got)
			}
			var count int
			if err := h.db.QueryRow(h.ctx, `SELECT attempt_count FROM jobs WHERE id=$1`, id).Scan(&count); err != nil || count != 0 {
				t.Fatalf("撤销的预留算了一次尝试：attempt_count=%d，err=%v", count, err)
			}
		})
	}
}

// TestSubmitRespectsReducedMaxConcurrent：调低并发上限后，恢复派发仍按当前上限核对已在途执行数，超出上限的旧预留被撤销。
func TestSubmitRespectsReducedMaxConcurrent(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
	first, second := h.addJob(), h.addJob()
	res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 2}}, nil, h.svc.prepare)
	if err != nil || len(res.Claims) != 2 {
		t.Fatalf("预留：%+v，err=%v", res, err)
	}
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 1 }), nil); err != nil {
		t.Fatalf("调低并发上限：%v", err)
	}
	h.restart()
	h.dispatch()

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("并发上限降为 1 后提交了 %d 次，期望 1 次", n)
	}
	if got := h.job(first); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("第一个预留应已提交：%+v", got)
	}
	if got := h.job(second); got.State != store.JobPending || got.ErrClass != engine.ErrClassReleased || got.HasToken {
		t.Fatalf("超出并发上限的第二个预留应被撤销：%+v", got)
	}
	var count int
	if err := h.db.QueryRow(h.ctx, `SELECT attempt_count FROM jobs WHERE id=$1`, second).Scan(&count); err != nil || count != 0 {
		t.Fatalf("撤销的预留不应计为尝试：attempt_count=%d，err=%v", count, err)
	}
}

// TestRotateCredentialWhileInFlight：旧凭据失效后，在途期间仍禁止改配置或换到其他账号，但允许为同一账号轮换新凭据，
// 刷新缓存并恢复对账收敛在途任务。
func TestRotateCredentialWhileInFlight(t *testing.T) {
	h := newHarness(t)
	if err := h.svc.Save(h.ctx, pool(), []byte("acct:sa@demo:key-v1")); err != nil {
		t.Fatalf("保存初始池：%v", err)
	}
	id := h.addJob()
	h.dispatch()
	s := h.job(id)
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndFailed})
	h.revokeKey("key-v1")

	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning {
		t.Fatalf("旧凭据失效期间不应提前结束：%+v", got)
	}
	if err := h.svc.Save(h.ctx, pool(), []byte("acct:other@demo:key-v2")); !errors.Is(err, ErrInUse) {
		t.Fatalf("在途时换到其他账号：err = %v，期望 ErrInUse", err)
	}
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Config = []byte(`{"project":"` + testNextProject + `"}`) }), []byte("acct:sa@demo:key-v2")); !errors.Is(err, ErrInUse) {
		t.Fatalf("在途时改配置并换同账号凭据：err = %v，期望 ErrInUse", err)
	}
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.Enabled = false }), []byte("acct:sa@demo:key-v2")); err != nil {
		t.Fatalf("同一账号轮换凭据失败：%v", err)
	}
	h.reconcile()
	if got := h.job(id); got.State != store.JobPending || got.ErrClass != errClassLost || got.HasToken {
		t.Fatalf("轮换新凭据后对账应收敛在途任务：%+v", got)
	}
}

// TestSubmitTagUniqueAndPersisted：每次提交持久化独有随机标记，不与固定 TagFor 重合，重启后对账使用同一标记。
func TestSubmitTagUniqueAndPersisted(t *testing.T) {
	if a, b := NewSubmitTag(1, 1), NewSubmitTag(1, 1); a == b || a == TagFor(1, 1) || !strings.HasPrefix(a, TagFor(1, 1)+"-") {
		t.Fatalf("NewSubmitTag 应生成带随机后缀的唯一标记：a=%q b=%q", a, b)
	}
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.prov.submitErr, h.prov.created = errors.New("响应丢失"), true
	h.dispatch()
	s := h.job(id)
	if s.SubmitTag == "" || s.SubmitTag == TagFor(s.AttemptID, s.Epoch) || !strings.HasPrefix(s.SubmitTag, TagFor(s.AttemptID, s.Epoch)+"-") {
		t.Fatalf("持久化的 submit_tag = %q，期望以 %s- 开头", s.SubmitTag, TagFor(s.AttemptID, s.Epoch))
	}
	if h.prov.submits[0].Tag != s.SubmitTag {
		t.Fatalf("Submit 用的标记 %q 与持久化 %q 不一致", h.prov.submits[0].Tag, s.SubmitTag)
	}
	// 在平台上放一条固定旧标记的失败构建，确认重启后对账用随机标记精确找回当前构建而非旧构建
	h.prov.mu.Lock()
	h.prov.builds[TagFor(s.AttemptID, s.Epoch)] = &fakeBuild{id: "old-failed", obs: Observation{State: StateEnded, End: EndFailed}}
	h.prov.mu.Unlock()
	h.prov.submitErr = nil
	h.restart()
	h.reconcile()
	if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) || got.ExternalID != "b-"+s.SubmitTag {
		t.Fatalf("重启后对账应找回随机标记对应的新构建：%+v", got)
	}
}

// TestRunReconcileNotBlockedBySlowSubmit：慢提交阻塞派发循环时，定时对账与取消循环仍独立运行并及时收敛其他任务。
func TestRunReconcileNotBlockedBySlowSubmit(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	first := h.addJob()
	h.dispatch()
	s := h.job(first)
	h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, first, store.CancelByUser)
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndCancelled})

	h.addJob()
	submitStarted := make(chan struct{})
	h.prov.onSubmit = func(ctx context.Context, _ Submission) {
		select {
		case <-submitStarted:
		default:
			close(submitStarted)
		}
		<-ctx.Done()
	}

	h.svc.cfg.ReconcileInterval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.Run(ctx)
	}()

	select {
	case <-submitStarted:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("第二个任务没有进入 Submit")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := h.job(first); got.State == store.JobCancelled {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	got := h.job(first)
	cancel()
	<-done

	if got.State != store.JobCancelled || got.Outcome != string(store.OutcomeCancelled) {
		t.Fatalf("慢提交阻塞了已取消任务的对账收敛：job = %+v", got)
	}
	h.prov.mu.Lock()
	cancels, observes := len(h.prov.cancels), h.prov.observes
	h.prov.mu.Unlock()
	if cancels == 0 || observes == 0 {
		t.Fatalf("对账未在慢提交期间运行：cancels=%d observes=%d", cancels, observes)
	}
}

// TestRunAutoResumesAfterPauseAndBudget：池因平台拒提暂停到期后，Service.Run 无需额外事件即自动定时唤醒重派；
// 月预算耗尽时 Dispatch 也会返回下个 UTC 月初的唤醒时间。
func TestRunAutoResumesAfterPauseAndBudget(t *testing.T) {
	t.Run("暂停到期后自动唤醒", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		id := h.addJob()
		h.svc.cfg.RejectPause = 200 * time.Millisecond
		h.svc.cfg.ReconcileInterval = time.Hour

		var rejected bool
		h.prov.submitErr = &RejectedError{Err: errors.New("429 临时配额不足")}
		h.prov.onSubmit = func(context.Context, Submission) {
			h.prov.mu.Lock()
			if rejected {
				h.prov.submitErr = nil
			} else {
				rejected = true
			}
			h.prov.mu.Unlock()
		}

		ctx, cancel := context.WithCancel(h.ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.svc.Run(ctx)
		}()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if h.prov.submitCount() >= 2 && h.job(id).State == store.JobRunning {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		<-done

		if n := h.prov.submitCount(); n < 2 {
			t.Fatalf("暂停到期后未自动恢复提交：submitCount=%d job=%+v", n, h.job(id))
		}
		if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
			t.Fatalf("暂停恢复后 job = %+v，期望 running/queued", got)
		}
	})

	t.Run("预算耗尽返回下月 UTC 唤醒时间", func(t *testing.T) {
		h := newHarness(t)
		h.savePool(func(p *Pool) { p.MonthlyMinutes = 5 })
		first := h.addJob()
		h.dispatch()
		h.start(first)
		s := h.job(first)
		h.prov.set(s.tag(), Observation{State: StateEnded, End: EndTimedOut})
		h.reconcile()
		h.exec(`UPDATE attempts SET exec_started_at = date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
			finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '6 minutes' WHERE id=$1`, s.AttemptID)

		nextMonthStart := func(ts time.Time) time.Time {
			u := ts.UTC()
			y, m := u.Year(), u.Month()+1
			if m > time.December {
				y++
				m = time.January
			}
			return time.Date(y, m, 1, 0, 0, 1, 0, time.UTC)
		}
		before := time.Now().UTC()
		retryAt, err := h.svc.Dispatch(h.ctx)
		after := time.Now().UTC()
		if err != nil {
			t.Fatal(err)
		}
		wantMin, wantMax := nextMonthStart(before), nextMonthStart(after)
		if retryAt.IsZero() || retryAt.Before(wantMin) || retryAt.After(wantMax) {
			t.Fatalf("预算耗尽后的 retryAt = %v，期望落在下一 UTC 月初窗口 [%v, %v]", retryAt, wantMin, wantMax)
		}
	})
}

// TestNextUTCMonth 独立验证 nextUTCMonth 在普通月中、月末、闰年、跨年与非 UTC 时区下的字面结果。
func TestNextUTCMonth(t *testing.T) {
	shanghai := time.FixedZone("UTC+8", 8*3600)
	pst := time.FixedZone("UTC-8", -8*3600)
	tests := []struct {
		name string
		in   time.Time
		want time.Time
	}{
		{"普通月中", time.Date(2026, 4, 15, 12, 30, 0, 0, time.UTC), time.Date(2026, 5, 1, 0, 0, 1, 0, time.UTC)},
		{"31日月末", time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 1, 0, time.UTC)},
		{"平年2月28日", time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 1, 0, time.UTC)},
		{"闰年2月29日", time.Date(2024, 2, 29, 23, 59, 59, 0, time.UTC), time.Date(2024, 3, 1, 0, 0, 1, 0, time.UTC)},
		{"12月跨年", time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)},
		{"东八区本地已跨月但UTC未跨月", time.Date(2026, 6, 1, 2, 0, 0, 0, shanghai), time.Date(2026, 6, 1, 0, 0, 1, 0, time.UTC)},
		{"西八区本地未跨月但UTC已跨月", time.Date(2026, 12, 31, 20, 0, 0, 0, pst), time.Date(2027, 2, 1, 0, 0, 1, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextUTCMonth(tt.in); !got.Equal(tt.want) {
				t.Fatalf("nextUTCMonth(%s) = %s，期望 %s", tt.in, got, tt.want)
			}
		})
	}
}

// TestRunRecoversAfterSkippedLockedCandidate：并发领取事务持有候选 job 行锁并最终未领取时，托管派发返回短重试时间，
// 锁释放后无需额外事件即可自动调度该 job。
func TestRunRecoversAfterSkippedLockedCandidate(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()

	tx, err := h.db.Begin(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(h.ctx) }()
	var locked int64
	if err := tx.QueryRow(h.ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, id).Scan(&locked); err != nil {
		t.Fatal(err)
	}

	retryAt, err := h.svc.Dispatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if retryAt.IsZero() || time.Until(retryAt) > time.Second {
		t.Fatalf("候选被行锁跳过时应返回近端 retryAt，实际 = %v", retryAt)
	}
	if h.prov.submitCount() != 0 {
		t.Fatalf("持锁期间不应提交：%d", h.prov.submitCount())
	}

	h.svc.cfg.ReconcileInterval = time.Hour
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.Run(ctx)
	}()
	// 让 Run 在行锁仍被持有时至少执行一轮 Dispatch，然后不发任何 hub.All 直接释放行锁
	time.Sleep(150 * time.Millisecond)
	if err := tx.Commit(h.ctx); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.prov.submitCount() == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("行锁释放后未自动重派：submitCount=%d", n)
	}
	if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("job = %+v，期望 running/queued", got)
	}
}

// TestRunRecoversAfterTransientDispatchError：派发遇临时错误时返回退避重试时间、不阻塞其余池，并在 Service.Run 中自动恢复。
func TestRunRecoversAfterTransientDispatchError(t *testing.T) {
	t.Run("单池出错不中断其他池并返回退避时间", func(t *testing.T) {
		h := newHarness(t)
		h.savePool(func(p *Pool) { p.Key = "a-broken" })
		h.savePool(func(p *Pool) { p.Key = "b-healthy" })
		broken := h.addJob(func(s *workflow.Spec) { s.Pool = "a-broken" })
		healthy := h.addJob(func(s *workflow.Spec) { s.Pool = "b-healthy" })

		h.svc.prepare = func(_ context.Context, _ store.Querier, j *cistore.Job, _, _ int64) (struct{}, error) {
			if j.ID == broken {
				return struct{}{}, errors.New("transient CAS read failure")
			}
			return struct{}{}, nil
		}

		retryAt, err := h.svc.Dispatch(h.ctx)
		if err == nil || !strings.Contains(err.Error(), "transient CAS read failure") {
			t.Fatalf("err = %v，期望返回临时错误", err)
		}
		if retryAt.IsZero() || time.Until(retryAt) > 2*time.Second {
			t.Fatalf("出错时应返回近端 retryAt，实际 = %v", retryAt)
		}
		if got := h.job(healthy); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
			t.Fatalf("另一个池不应被前一个池的错误中断：%+v", got)
		}
	})

	t.Run("Service.Run 遇临时错误后无需新事件自动恢复", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		id := h.addJob()
		h.svc.cfg.ReconcileInterval = time.Hour

		var calls atomic.Int32
		h.svc.prepare = func(context.Context, store.Querier, *cistore.Job, int64, int64) (struct{}, error) {
			if calls.Add(1) == 1 {
				return struct{}{}, errors.New("transient CAS read failure")
			}
			return struct{}{}, nil
		}

		ctx, cancel := context.WithCancel(h.ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.svc.Run(ctx)
		}()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if h.prov.submitCount() == 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		cancel()
		<-done

		if n := h.prov.submitCount(); n != 1 {
			t.Fatalf("临时错误恢复后未自动重派：submitCount=%d calls=%d", n, calls.Load())
		}
		if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
			t.Fatalf("job = %+v，期望 running/queued", got)
		}
	})
}

// TestFullPageSkippedLockedCandidateTriggersRetry：满页（300 条不适配候选）翻页时，若队首可执行候选被并发事务持行锁跳过，
// 仍应检测到页内缺口并返回短重试时间；没有被锁行时满页不误报短重试。
func TestFullPageSkippedLockedCandidateTriggersRetry(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	head := h.addJob()
	for range scheduler.CandidateLimit {
		h.addJob(func(s *workflow.Spec) { s.CPU = 4 })
	}

	tx, err := h.db.Begin(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(h.ctx) }()
	var locked int64
	if err := tx.QueryRow(h.ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, head).Scan(&locked); err != nil {
		t.Fatal(err)
	}

	retryAt, err := h.svc.Dispatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if retryAt.IsZero() || time.Until(retryAt) > time.Second {
		t.Fatalf("满页跳过队首被锁候选时应返回近端 retryAt，实际 = %v", retryAt)
	}
	if n := h.prov.submitCount(); n != 0 {
		t.Fatalf("持锁期间不应提交：%d", n)
	}

	if err := tx.Commit(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.dispatch()
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("释放锁后应提交队首 job：submits=%d", n)
	}
	if got := h.job(head); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("head job = %+v，期望 running/queued", got)
	}

	// 队首领走后只剩 300 条不适配任务且没有任何行被锁：满页翻页不应误报短重试
	retryAt, err = h.svc.Dispatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !retryAt.IsZero() {
		t.Fatalf("无锁竞争的满页不应安排重试：retryAt = %v", retryAt)
	}
}

// TestMaxTimeoutBoundary：平台声明最大执行时限（如 Cloud Build 的 24 小时）时，扣除余量后恰好能容纳的 job 正常提交，
// 超过上限的 job（1426、1440 分钟）在匹配阶段被拒绝并写出原因，不会向平台发越界请求或触发池暂停。
func TestMaxTimeoutBoundary(t *testing.T) {
	h := newHarness(t)
	h.prov.maxTimeout = 24 * time.Hour
	h.savePool()

	tooLong1 := h.addJob(func(s *workflow.Spec) { s.TimeoutMinutes = 1426 })
	tooLong2 := h.addJob(func(s *workflow.Spec) { s.TimeoutMinutes = 1440 })
	okJob := h.addJob(func(s *workflow.Spec) { s.TimeoutMinutes = 1425 })
	h.dispatch()

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("提交了 %d 次，期望只提交 1425 分钟的 1 个 job", n)
	}
	if sub := h.prov.submits[0]; sub.Timeout != 24*time.Hour {
		t.Fatalf("1425 分钟 job 提交时限 = %s，期望 24h0m0s", sub.Timeout)
	}
	if got := h.job(okJob); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("1425 分钟 job 应已提交：%+v", got)
	}
	for _, id := range []int64{tooLong1, tooLong2} {
		var state store.JobState
		var skip string
		if err := h.db.QueryRow(h.ctx, `SELECT state, coalesce(last_skip_reason, '') FROM jobs WHERE id=$1`, id).Scan(&state, &skip); err != nil {
			t.Fatal(err)
		}
		if state != store.JobPending || !strings.Contains(skip, "1425 分钟") {
			t.Fatalf("超限 job %d：state=%s skip=%q，期望保持 pending 且提示 1425 分钟上限", id, state, skip)
		}
	}
	if p, err := GetPool(h.ctx, h.db, testPool); err != nil || h.svc.Status(h.ctx, p) != "" {
		t.Fatalf("超限 job 不应暂停池：status=%q err=%v", h.svc.Status(h.ctx, p), err)
	}
}

// TestCancelledManagedEffectsFinishOrder：已请求取消的托管 effects 任务，不论由 Runner 先上报 infra.runner_shutdown 结束
// 还是由平台对账 EndCancelled 结束，均收敛为 cancelled，且绝不自动重试。
func TestCancelledManagedEffectsFinishOrder(t *testing.T) {
	for _, completeFirst := range []bool{true, false} {
		name := "对账先结束"
		if completeFirst {
			name = "Runner 先上报退出"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.savePool()
			id := h.addJob(withEffects)
			h.dispatch()
			h.start(id)
			s := h.job(id)

			var runID int64
			if err := h.db.QueryRow(h.ctx, `SELECT run_id FROM jobs WHERE id=$1`, id).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return h.eng.CancelRun(h.ctx, tx, runID, store.CancelByUser) }); err != nil {
				t.Fatal(err)
			}

			if completeFirst {
				if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
					runs, err := cistore.LockRunsOfJob(h.ctx, tx, id)
					if err != nil {
						return err
					}
					j, err := cistore.GetJob(h.ctx, tx, id, true)
					if err != nil {
						return err
					}
					return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{
						Outcome:  store.OutcomeInfraError,
						ErrClass: "infra.runner_shutdown",
						Message:  "Runner 正在退出",
					}, runs)
				}); err != nil {
					t.Fatal(err)
				}
			}

			h.prov.set(s.tag(), Observation{State: StateEnded, End: EndCancelled})
			h.reconcile()

			got := h.job(id)
			if got.State != store.JobCancelled || got.Attempts != 1 || got.HasToken {
				t.Fatalf("job = %+v，期望 cancelled、attempts=1 且作废 token", got)
			}
		})
	}
}

// TestStaleRejectedDoesNotPauseRotatedPool：旧凭据发起 Submit 尚未返回期间管理员轮换了同账号新凭据，
// 旧提交随后返回的 RejectedError 仍结束并重排该次 attempt，但不能覆盖新配置去暂停池，新凭据可立即提交成功。
func TestStaleRejectedDoesNotPauseRotatedPool(t *testing.T) {
	h := newHarness(t)
	if err := h.svc.Save(h.ctx, pool(), []byte("acct:sa@demo:old")); err != nil {
		t.Fatal(err)
	}
	h.revokeKey("old")
	id := h.addJob()

	rotated := false
	h.prov.onSubmit = func(context.Context, Submission) {
		h.prov.mu.Lock()
		if rotated {
			h.prov.mu.Unlock()
			return
		}
		rotated = true
		h.prov.mu.Unlock()
		if err := h.svc.Save(h.ctx, pool(), []byte("acct:sa@demo:new")); err != nil {
			t.Errorf("Submit 在途期间轮换同账号凭据失败：%v", err)
		}
	}

	h.dispatch()
	p, err := GetPool(h.ctx, h.db, testPool)
	if err != nil {
		t.Fatal(err)
	}
	if p.PausedUntil != nil || h.svc.Status(h.ctx, p) != "" {
		t.Fatalf("旧凭据迟到的拒绝不应暂停已轮换新凭据的池：paused=%v status=%q lastErr=%q", p.PausedUntil, h.svc.Status(h.ctx, p), p.LastError)
	}
	if n := h.prov.submitCount(); n != 2 {
		t.Fatalf("旧提交被拒但不暂停池后，应立即用新凭据重试提交：submits=%d", n)
	}
	if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) || got.Attempts != 2 {
		t.Fatalf("轮换新凭据后 job = %+v，期望 running/queued 且 attempts=2", got)
	}
}

// TestCancelDuringSubmitKeepsCancelReason：提交在途期间用户取消 run，随后平台返回成功（MarkQueued）或结果不明（MarkUnknown）
// 仍保留阶段与平台标识更新，但不得覆盖已受理取消的任务说明。
func TestCancelDuringSubmitKeepsCancelReason(t *testing.T) {
	tests := []struct {
		name      string
		submitErr error
		wantPhase cistore.Phase
		wantExtID bool
	}{
		{"提交成功回包", nil, cistore.PhaseQueued, true},
		{"提交结果不明回包", errors.New("连接中断"), cistore.PhaseUnknown, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.savePool()
			id := h.addJob()
			h.prov.submitErr = tt.submitErr

			var cancelReason string
			h.prov.onSubmit = func(context.Context, Submission) {
				var runID int64
				if err := h.db.QueryRow(h.ctx, `SELECT run_id FROM jobs WHERE id=$1`, id).Scan(&runID); err != nil {
					t.Errorf("查询 run_id：%v", err)
					return
				}
				if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return h.eng.CancelRun(h.ctx, tx, runID, store.CancelByUser) }); err != nil {
					t.Errorf("取消 run：%v", err)
					return
				}
				cancelReason = h.job(id).Reason
			}

			h.dispatch()
			got := h.job(id)
			var cancelReq bool
			if err := h.db.QueryRow(h.ctx, `SELECT cancel_requested FROM jobs WHERE id=$1`, id).Scan(&cancelReq); err != nil {
				t.Fatal(err)
			}
			if !cancelReq || got.Phase != string(tt.wantPhase) {
				t.Fatalf("cancel_requested=%v phase=%s，期望 true/%s", cancelReq, got.Phase, tt.wantPhase)
			}
			if tt.wantExtID && got.ExternalID == "" {
				t.Fatalf("成功回包应记录 external_id：%+v", got)
			}
			if cancelReason == "" || got.Reason != cancelReason {
				t.Fatalf("回包覆盖了取消原因：got=%q want=%q", got.Reason, cancelReason)
			}
		})
	}
}

// TestRejectedPauseWriteFailureDoesNotBurnRetries：平台拒提时若暂停池写入失败，整笔事务回滚，job 留在 submitting
// 等待对账恢复，不会在池未暂停的情况下连续重试耗尽重试额度。
func TestRejectedPauseWriteFailureDoesNotBurnRetries(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.prov.submitErr = &RejectedError{Err: errors.New("429 quota exceeded")}
	h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause CHECK (paused_until IS NULL)`)
	h.svc.cfg.ReconcileInterval = time.Hour

	// 同步完成首次派发，消除后台循环启动时序抖动；暂停写入失败回滚后 job 留在 submitting
	h.dispatch()
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("首次派发应提交 1 次：submits=%d", n)
	}
	// 后续同步派发与后台循环唤醒都不应在池未暂停的情况下重复提交
	h.dispatch()
	ctx, cancel := context.WithTimeout(h.ctx, 150*time.Millisecond)
	defer cancel()
	h.svc.Run(ctx)

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("暂停写入失败后不应连续重试提交：submits=%d", n)
	}
	if got := h.job(id); got.State != store.JobRunning || got.Phase != string(cistore.PhaseSubmitting) || got.Attempts != 1 {
		t.Fatalf("暂停写入失败应回滚重排并留在 submitting：job = %+v", got)
	}
}

// TestRejectedPauseWriteFailurePausesPoolBatch：并发池中有多个任务时，首个任务被平台拒提且暂停写入事务失败，
// 同一版本的池必须在本地进入退避，普通唤醒不得在退避窗口内继续提交同批其他预留任务；更新池配置后立即解除本地退避。
func TestRejectedPauseWriteFailurePausesPoolBatch(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
	first, second := h.addJob(), h.addJob()
	h.prov.submitErr = &RejectedError{Err: errors.New("429 quota exceeded")}
	h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_batch CHECK (paused_until IS NULL)`)
	h.svc.cfg.ReconcileInterval = time.Hour

	ctx, cancel := context.WithTimeout(h.ctx, 300*time.Millisecond)
	defer cancel()
	var submits atomic.Int32
	h.prov.onSubmit = func(context.Context, Submission) {
		if submits.Add(1) >= 2 {
			cancel()
		}
	}
	h.svc.Run(ctx)

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("暂停写入失败后，退避窗口内不应继续提交同池第二个任务：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
	}
	if s1, s2 := h.job(first), h.job(second); s1.Phase != string(cistore.PhaseSubmitting) || s2.Phase != string(cistore.PhaseReserved) {
		t.Fatalf("期望 first=submitting second=reserved，实际 first=%+v second=%+v", s1, s2)
	}

	// 即使再通过普通唤醒触发 Dispatch，同一版本的池在退避期内仍不继续提交
	retryAt, err := h.svc.Dispatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if retryAt.IsZero() || time.Until(retryAt) <= 0 {
		t.Fatalf("本地退避期间应返回未来恢复时间：retryAt=%v", retryAt)
	}
	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("普通 Dispatch 不应提前放行本地退避中的池：submits=%d", n)
	}

	// 管理员恢复配置并保存新版本池后，本地退避立即解除，第二个预留任务被正常提交
	h.prov.submitErr = nil
	h.prov.onSubmit = nil
	h.exec(`ALTER TABLE ci_managed_pools DROP CONSTRAINT fail_pause_batch`)
	if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 3 }), nil); err != nil {
		t.Fatal(err)
	}
	h.dispatch()
	if n := h.prov.submitCount(); n != 2 {
		t.Fatalf("更新池版本后应立即解除本地退避并提交第二个任务：submits=%d", n)
	}
	if s2 := h.job(second); s2.State != store.JobRunning || s2.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("第二个任务应已提交排队：%+v", s2)
	}
}

type commitHookTracer struct {
	mu       sync.Mutex
	onCommit func()
}

type commitHookKey struct{}

func (t *commitHookTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(strings.TrimSpace(data.SQL), "commit") {
		return context.WithValue(ctx, commitHookKey{}, true)
	}
	return ctx
}

func (t *commitHookTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err != nil || ctx.Value(commitHookKey{}) == nil {
		return
	}
	t.mu.Lock()
	fn := t.onCommit
	t.onCommit = nil
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// TestLocalPausePreservedAcrossStaleReads：旧快照 Status(v1) 与回滚事务内的 StatusInTx(draft)
// 遇到版本不匹配时只忽略而不删除当前版本的本地暂停。
func TestLocalPausePreservedAcrossStaleReads(t *testing.T) {
	t.Run("读取旧快照不删除当前版本暂停", func(t *testing.T) {
		h := newHarness(t)
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
		v1, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2; p.MonthlyMinutes = 100 })
		first, second := h.addJob(), h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_v1 CHECK (paused_until IS NULL)`)

		h.dispatch()
		if n := h.prov.submitCount(); n != 1 {
			t.Fatalf("首次派发 submits=%d，期望 1", n)
		}
		// 用旧快照 v1 调用 Status，不得删除当前版本 v2 的本地暂停
		_ = h.svc.Status(h.ctx, v1)

		v2, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		if status := h.svc.Status(h.ctx, v2); status == "" {
			t.Fatal("读取旧快照后当前版本 v2 的本地暂停被误删")
		}
		h.dispatch()
		if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
			t.Fatalf("读取旧快照后提前提交了第二个任务：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
		}
	})

	t.Run("回滚事务内的StatusInTx不删除当前版本暂停", func(t *testing.T) {
		h := newHarness(t)
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
		first, second := h.addJob(), h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_rb CHECK (paused_until IS NULL)`)

		h.dispatch()
		if n := h.prov.submitCount(); n != 1 {
			t.Fatalf("首次派发 submits=%d，期望 1", n)
		}
		rollbackErr := errors.New("abort save")
		err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 3 }), nil, func(tx pgx.Tx) error {
			draft, err := GetPool(h.ctx, tx, testPool)
			if err != nil {
				return err
			}
			_ = h.svc.StatusInTx(h.ctx, tx, draft)
			return rollbackErr
		})
		if !errors.Is(err, rollbackErr) {
			t.Fatalf("Save err=%v，期望 %v", err, rollbackErr)
		}

		cur, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		if status := h.svc.Status(h.ctx, cur); status == "" {
			t.Fatal("回滚事务内的 StatusInTx 误删了当前版本的本地暂停")
		}
		h.dispatch()
		if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
			t.Fatalf("回滚后提前提交了第二个任务：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
		}
	})
}

// TestLocalPausePreservedAcrossCommitRaces：Save/Delete 提交后返回前，若并发 Dispatch 已为新版本或同名重建池
// 建立了本地暂停，按被替换/删除旧版本精确清理不得误删新版本的本地暂停。
func TestLocalPausePreservedAcrossCommitRaces(t *testing.T) {
	newTracedHarness := func(t *testing.T) (*harness, *commitHookTracer) {
		t.Helper()
		h := newHarness(t)
		tracer := &commitHookTracer{}
		cfg := h.db.Pool.Config().Copy()
		cfg.ConnConfig.Tracer = tracer
		tp, err := pgxpool.NewWithConfig(h.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tp.Close)
		h.db = store.New(tp)
		h.restart()
		return h, tracer
	}

	t.Run("Save提交后返回前并发建立的新版本暂停不被误删", func(t *testing.T) {
		h, tracer := newTracedHarness(t)
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
		first, second := h.addJob(), h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_save_race CHECK (paused_until IS NULL)`)

		var racedErr error
		var raced bool
		tracer.mu.Lock()
		tracer.onCommit = func() {
			raced = true
			_, racedErr = h.svc.Dispatch(h.ctx)
		}
		tracer.mu.Unlock()

		if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 2; p.MonthlyMinutes = 200 }), nil); err != nil {
			t.Fatal(err)
		}
		if !raced || racedErr != nil {
			t.Fatalf("未触发 Save 提交后并发 Dispatch：raced=%v err=%v", raced, racedErr)
		}
		if n := h.prov.submitCount(); n != 1 {
			t.Fatalf("并发 Dispatch submits=%d，期望 1", n)
		}
		h.dispatch()
		if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
			t.Fatalf("Save 返回清理误删了新版本的本地暂停：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
		}
	})

	t.Run("Delete提交后返回前同名重建并建立的新版本暂停不被误删", func(t *testing.T) {
		h, tracer := newTracedHarness(t)
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
		first, second := h.addJob(), h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_del_race CHECK (paused_until IS NULL)`)

		var racedErr error
		var raced bool
		tracer.mu.Lock()
		tracer.onCommit = func() {
			raced = true
			if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 2 }), []byte("credential")); err != nil {
				racedErr = err
				return
			}
			_, racedErr = h.svc.Dispatch(h.ctx)
		}
		tracer.mu.Unlock()

		if err := h.svc.Delete(h.ctx, testPool); err != nil {
			t.Fatal(err)
		}
		if !raced || racedErr != nil {
			t.Fatalf("未触发 Delete 提交后同名重建与 Dispatch：raced=%v err=%v", raced, racedErr)
		}
		if n := h.prov.submitCount(); n != 1 {
			t.Fatalf("并发 Dispatch submits=%d，期望 1", n)
		}
		h.dispatch()
		if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
			t.Fatalf("Delete 返回清理误删了重建池的本地暂停：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
		}
	})

	t.Run("Delete时钟回拨后同名重建的新版本暂停不被误删", func(t *testing.T) {
		h, tracer := newTracedHarness(t)
		h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
		// 模拟旧池 updated_at 领先于随后重建时的数据库时钟
		h.exec(`UPDATE ci_managed_pools SET updated_at=clock_timestamp() + interval '1 minute' WHERE key=$1`, testPool)
		first, second := h.addJob(), h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_clock_skew CHECK (paused_until IS NULL)`)

		var racedErr error
		var raced bool
		tracer.mu.Lock()
		tracer.onCommit = func() {
			raced = true
			if err := h.svc.Save(h.ctx, pool(func(p *Pool) { p.MaxConcurrent = 2 }), []byte("credential")); err != nil {
				racedErr = err
				return
			}
			_, racedErr = h.svc.Dispatch(h.ctx)
		}
		tracer.mu.Unlock()

		if err := h.svc.Delete(h.ctx, testPool); err != nil {
			t.Fatal(err)
		}
		if !raced || racedErr != nil {
			t.Fatalf("未触发时钟回拨后的 Delete 并发重建：raced=%v err=%v", raced, racedErr)
		}
		h.dispatch()
		if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
			t.Fatalf("时钟回拨下旧 Delete 误删了重建池的本地暂停：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
		}
	})
}

type rollbackHookTracer struct {
	mu         sync.Mutex
	onRollback func()
}

type rollbackHookKey struct{}

func (t *rollbackHookTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(strings.TrimSpace(data.SQL), "rollback") {
		return context.WithValue(ctx, rollbackHookKey{}, true)
	}
	return ctx
}

func (t *rollbackHookTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err != nil || ctx.Value(rollbackHookKey{}) == nil {
		return
	}
	t.mu.Lock()
	fn := t.onRollback
	t.onRollback = nil
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// TestDeletedPoolLeavesNoStaleCacheEntries：池升级或删除后，迟到的旧版本本地暂停回退或旧快照 Status 读取
// 均不得把失效版本写回并永久残留在进程内缓存中。
func TestDeletedPoolLeavesNoStaleCacheEntries(t *testing.T) {
	t.Run("暂停回滚后池已升级并删除不残留旧暂停", func(t *testing.T) {
		h := newHarness(t)
		tracer := &rollbackHookTracer{}
		cfg := h.db.Pool.Config().Copy()
		cfg.ConnConfig.Tracer = tracer
		tp, err := pgxpool.NewWithConfig(h.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tp.Close)
		h.db = store.New(tp)
		h.restart()

		h.savePool()
		id := h.addJob()
		h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}
		h.exec(`ALTER TABLE ci_managed_pools ADD CONSTRAINT fail_pause_late CHECK (paused_until IS NULL)`)

		var saveErr error
		var hooked bool
		tracer.mu.Lock()
		tracer.onRollback = func() {
			hooked = true
			saveErr = h.svc.Save(h.ctx, pool(func(p *Pool) { p.Enabled = false }), nil)
		}
		tracer.mu.Unlock()

		h.dispatch()
		if !hooked || saveErr != nil {
			t.Fatalf("未在暂停回滚后触发 Save：hooked=%v err=%v", hooked, saveErr)
		}
		// 删池之前且远在默认 5 分钟退避到期之前，旧版本票据已失效，绝不应把旧暂停写进 localPauses
		h.svc.mu.Lock()
		beforePauses := len(h.svc.localPauses)
		beforeInflight := len(h.svc.inflight)
		h.svc.mu.Unlock()
		if beforePauses != 0 || beforeInflight != 0 {
			t.Fatalf("池升级后迟到回退不应写入旧暂停或残留票据：localPauses=%d inflight=%d", beforePauses, beforeInflight)
		}
		h.submittedAgo(id, defaultSubmitTimeout+recordTimeout+testAbsentAfter+time.Second)
		h.reconcile()
		if err := h.svc.Delete(h.ctx, testPool); err != nil {
			t.Fatalf("Delete 失败：%v", err)
		}
		h.dispatch()
		h.reconcile()
		if _, err := h.svc.Pools(h.ctx); err != nil {
			t.Fatal(err)
		}

		h.svc.mu.Lock()
		pauses := len(h.svc.localPauses)
		h.svc.mu.Unlock()
		if pauses != 0 {
			t.Fatalf("删池后 localPauses 不应有残留：%d", pauses)
		}
	})

	t.Run("旧快照读取Provider后删池不残留旧缓存", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		v1, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		h.savePool(func(p *Pool) { p.MaxConcurrent = 4 })
		// 用旧快照 v1 触发 Status，删池前就已经不得把旧版本 v1 写回 providers 缓存
		_ = h.svc.Status(h.ctx, v1)
		h.svc.mu.Lock()
		beforeDelete := len(h.svc.providers)
		h.svc.mu.Unlock()
		if beforeDelete != 0 {
			t.Fatalf("旧快照 Status 返回后不应写入 providers 缓存：%d", beforeDelete)
		}
		if err := h.svc.Delete(h.ctx, testPool); err != nil {
			t.Fatalf("Delete 失败：%v", err)
		}
		h.dispatch()
		h.reconcile()

		h.svc.mu.Lock()
		provs := len(h.svc.providers)
		h.svc.mu.Unlock()
		if provs != 0 {
			t.Fatalf("删池后 providers 缓存不应残留旧版本：%d", provs)
		}
	})

	t.Run("构造Provider期间发生删池不回写缓存", func(t *testing.T) {
		h := newHarness(t)
		h.savePool()
		v1, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		var (
			deleted   bool
			deleteErr error
		)
		origFactory := h.svc.factories[testProvider]
		h.svc.factories[testProvider] = func(cfg json.RawMessage, cred []byte) (Provider, error) {
			if !deleted {
				deleted = true
				deleteErr = h.svc.Delete(h.ctx, testPool)
			}
			return origFactory(cfg, cred)
		}

		_ = h.svc.Status(h.ctx, v1)
		if !deleted || deleteErr != nil {
			t.Fatalf("未在构造 Provider 期间触发删除：deleted=%v err=%v", deleted, deleteErr)
		}
		h.svc.mu.Lock()
		provs := len(h.svc.providers)
		inflight := len(h.svc.inflight)
		h.svc.mu.Unlock()
		if provs != 0 || inflight != 0 {
			t.Fatalf("构造期间删池后不得回写或残留缓存：providers=%d inflight=%d", provs, inflight)
		}
	})
}

// TestOtherPoolChangeDuringDBOutageKeepsLocalPause：无关池 B 的新建或更新叠加数据库故障（锁表超时）时，
// 池 A 在拒提写暂停失败后无需二次查库即可保留本地退避，解锁后不会提前提交同池第二个任务。
func TestOtherPoolChangeDuringDBOutageKeepsLocalPause(t *testing.T) {
	tests := []struct {
		name      string
		precreate bool
	}{
		{"新建无关池B", false},
		{"更新既有无关池B", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			cfg := h.db.Pool.Config().Copy()
			cfg.ConnConfig.RuntimeParams["lock_timeout"] = "150ms"
			tp, err := pgxpool.NewWithConfig(h.ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tp.Close)
			rawDB := h.db
			h.db = store.New(tp)
			h.restart()

			h.savePool(func(p *Pool) { p.MaxConcurrent = 2 })
			if tt.precreate {
				// 预建池 B 使 B 的初始版本严格大于 A，确保更新 B 时 oldVersion > poolA.Version
				h.savePool(func(p *Pool) {
					p.Key = "other-pool"
					p.Enabled = false
					p.MaxConcurrent = 1
				})
			}
			first, second := h.addJob(), h.addJob()
			h.prov.submitErr = &RejectedError{Err: errors.New("429 quota")}

			lockHeld := make(chan struct{})
			releaseLock := make(chan struct{})
			lockErr := make(chan error, 1)
			var otherSaveErr error
			var hooked bool
			h.prov.onSubmit = func(context.Context, Submission) {
				if hooked {
					return
				}
				hooked = true
				var cred []byte
				if !tt.precreate {
					cred = []byte("credential")
				}
				otherSaveErr = h.svc.Save(h.ctx, pool(func(p *Pool) {
					p.Key = "other-pool"
					p.Enabled = false
					p.MaxConcurrent = 2
				}), cred)
				go func() {
					lockErr <- rawDB.Tx(h.ctx, func(tx pgx.Tx) error {
						if _, err := tx.Exec(h.ctx, `LOCK TABLE ci_managed_pools IN ACCESS EXCLUSIVE MODE`); err != nil {
							return err
						}
						close(lockHeld)
						<-releaseLock
						return nil
					})
				}()
				waitLockHeld(t, lockHeld, releaseLock, lockErr)
			}

			h.dispatch()
			close(releaseLock)
			if err := <-lockErr; err != nil {
				t.Fatalf("持锁事务：%v", err)
			}
			if !hooked || otherSaveErr != nil {
				t.Fatalf("未触发无关池保存：hooked=%v err=%v", hooked, otherSaveErr)
			}
			if n := h.prov.submitCount(); n != 1 {
				t.Fatalf("首次派发 submits=%d，期望 1", n)
			}

			// 数据库恢复且清除错误后，池 A 的版本未变且仍在本地 5 分钟退避期内，再次派发不得提前提交第二个任务
			h.prov.onSubmit = nil
			h.prov.submitErr = nil
			h.dispatch()
			if n := h.prov.submitCount(); n != 1 || h.job(first).Phase != string(cistore.PhaseSubmitting) || h.job(second).Phase != string(cistore.PhaseReserved) {
				t.Fatalf("无关池变更叠加表故障不应丢失池 A 的本地退避：submits=%d first=%+v second=%+v", n, h.job(first), h.job(second))
			}
		})
	}
}

// TestSubmitRetryReleasesInflightTickets：写提交意图事务在 COMMIT 时因 40001 重试（无论最终重试成功还是重试耗尽），
// 每次重试前都必须释放上一次注册的在途 ticket，函数返回后 inflight 严格为空。
func TestSubmitRetryReleasesInflightTickets(t *testing.T) {
	tests := []struct {
		name        string
		failFirst   int
		wantSubmits int
		wantCalls   int64
	}{
		{"重试2次后成功", 2, 1, 3},
		{"重试耗尽失败", 10, 0, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.savePool()
			id := h.addJob()
			res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
			if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != id {
				t.Fatalf("预留：%v %+v", err, res.Claims)
			}
			c := res.Claims[0]

			// 利用非事务序列与 DEFERRABLE INITIALLY DEFERRED 约束触发器，在 COMMIT 阶段（MarkSubmitting 与 beginVersionOp 之后）注入 40001
			h.exec(`CREATE SEQUENCE test_submit_40001_seq`)
			h.exec(fmt.Sprintf(`CREATE FUNCTION test_fail_submit_commit() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF nextval('test_submit_40001_seq') <= %d THEN
					RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
				END IF;
				RETURN NEW;
			END;
			$$`, tt.failFirst))
			h.exec(`CREATE CONSTRAINT TRIGGER trg_fail_submit_commit
				AFTER UPDATE OF phase ON attempts
				DEFERRABLE INITIALLY DEFERRED
				FOR EACH ROW WHEN (OLD.phase = 'reserved' AND NEW.phase = 'submitting')
				EXECUTE FUNCTION test_fail_submit_commit()`)

			h.svc.submit(h.ctx, testPool, scheduler.Reservation{JobID: c.Job.ID, AttemptID: c.AttemptID, Epoch: c.Epoch})

			var calls int64
			if err := h.db.QueryRow(h.ctx, `SELECT last_value FROM test_submit_40001_seq`).Scan(&calls); err != nil {
				t.Fatal(err)
			}
			if calls != tt.wantCalls {
				t.Fatalf("触发器调用次数 = %d，期望 %d", calls, tt.wantCalls)
			}
			if n := h.prov.submitCount(); n != tt.wantSubmits {
				t.Fatalf("平台提交次数 = %d，期望 %d", n, tt.wantSubmits)
			}
			h.svc.mu.Lock()
			inflight := len(h.svc.inflight)
			h.svc.mu.Unlock()
			if inflight != 0 {
				t.Fatalf("提交事务重试后 inflight 不应残留票据：%d", inflight)
			}
		})
	}
}

// TestDispatchFairnessAcrossPools：排在前面的托管池持续释放槽位并有新任务时，单轮有进展批次数受上限约束，
// 及时交回外层给后续空闲池派发机会，且返回立即重试时间继续处理剩余任务。
func TestDispatchFairnessAcrossPools(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) { p.Key = "a-busy" })
	h.savePool(func(p *Pool) {
		p.Key = "b-idle"
		p.Config = []byte(`{"project":"` + testNextProject + `"}`)
	})

	bJob := h.addJob(func(s *workflow.Spec) { s.Pool = "b-idle" })
	h.addJob(func(s *workflow.Spec) { s.Pool = "a-busy" })
	h.addJob(func(s *workflow.Spec) { s.Pool = "a-busy" })

	var (
		prevTag  string
		addedA   int
		firstBAt = -1
	)
	const extraA = 20
	h.prov.onSubmit = func(_ context.Context, s Submission) {
		if prevTag != "" {
			h.prov.set(prevTag, Observation{State: StateEnded, End: EndTimedOut})
			h.reconcile()
		}
		prevTag = s.Tag
		if addedA < extraA {
			addedA++
			h.addJob(func(sp *workflow.Spec) { sp.Pool = "a-busy" })
		}
	}
	h.next.onSubmit = func(context.Context, Submission) {
		if firstBAt < 0 {
			firstBAt = h.prov.submitCount()
		}
	}

	retryAt, err := h.svc.Dispatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if firstBAt < 0 || firstBAt >= extraA {
		t.Fatalf("繁忙池 a 饿死了空闲池 b：firstBAt=%d aSubmits=%d bSubmits=%d", firstBAt, h.prov.submitCount(), h.next.submitCount())
	}
	if got := h.job(bJob); got.State != store.JobRunning || got.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("b 池任务应已提交：%+v", got)
	}
	if retryAt.IsZero() || time.Until(retryAt) > time.Second {
		t.Fatalf("交回外层后应返回立即重试时间以继续派发 a 池：retryAt=%v", retryAt)
	}
}

// TestReconcileSlowPoolDoesNotBlockOtherPool：一个池的 Observe 阻塞跨过对账周期时，其他健康池仍按周期执行取消与终态确认，
// 且慢池本身不会发生并发重入。
func TestReconcileSlowPoolDoesNotBlockOtherPool(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) { p.Key = "a-slow" })
	h.savePool(func(p *Pool) {
		p.Key = "b-fast"
		p.Config = []byte(`{"project":"` + testNextProject + `"}`)
	})

	h.addJob(func(s *workflow.Spec) { s.Pool = "a-slow" })
	second := h.addJob(func(s *workflow.Spec) { s.Pool = "b-fast" })
	h.dispatch()

	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowCalls atomic.Int32
	h.prov.onObserve = func() {
		if slowCalls.Add(1) == 1 {
			close(slowEntered)
		}
		<-releaseSlow
	}
	secondTag := h.job(second).tag()
	h.next.onCancel = func(_ context.Context, _ string) error {
		h.next.set(secondTag, Observation{State: StateEnded, End: EndCancelled})
		return nil
	}

	h.svc.cfg.ReconcileInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.runReconcile(ctx)
	}()

	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		close(releaseSlow)
		cancel()
		<-done
		t.Fatal("慢池没有进入 Observe")
	}

	// 在慢池持续阻塞期间给健康池写入取消，平台在真正收到 Cancel 后才转终态，避免首轮 Observe 提前收敛误判
	h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, second, store.CancelByUser)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.job(second).State == store.JobCancelled {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	gotSecond := h.job(second)
	slowCountWhileBlocked := slowCalls.Load()
	h.next.mu.Lock()
	fastCancels := len(h.next.cancels)
	h.next.mu.Unlock()

	close(releaseSlow)
	cancel()
	<-done

	if gotSecond.State != store.JobCancelled || fastCancels == 0 {
		t.Fatalf("慢池阻塞了健康池取消与收敛：state=%s fastCancels=%d", gotSecond.State, fastCancels)
	}
	if slowCountWhileBlocked != 1 {
		t.Fatalf("慢池在对账未结束前被并发重入：calls=%d", slowCountWhileBlocked)
	}
}

// TestReconcileQueueFIFOAndDedup 确定性验证对账队列的 FIFO 顺序与同池去重更新语义：
// 再次入队同一池时覆盖为最新批次且保留原有队位，不允许后来池插队或反转出队顺序。
func TestReconcileQueueFIFOAndDedup(t *testing.T) {
	svc := &Service{reconciling: map[string]bool{}}
	q := newReconcileQueue()

	batchA := poolBatch{key: "pool-a", items: []*inflight{{Pool: "pool-a"}}}
	batchB1 := poolBatch{key: "pool-b", items: []*inflight{{Pool: "pool-b", ExternalID: "v1"}}}
	batchB2 := poolBatch{key: "pool-b", items: []*inflight{{Pool: "pool-b", ExternalID: "v2"}}}
	batchC := poolBatch{key: "pool-c", items: []*inflight{{Pool: "pool-c"}}}

	q.enqueue(svc, []poolBatch{batchA, batchB1})
	q.enqueue(svc, []poolBatch{batchB2, batchC})

	gotA, ok := q.dequeue(svc)
	if !ok || gotA.key != "pool-a" {
		t.Fatalf("第 1 次出队 = (%+v, %v)，期望 pool-a", gotA, ok)
	}
	gotB, ok := q.dequeue(svc)
	if !ok || gotB.key != "pool-b" || len(gotB.items) != 1 || gotB.items[0].ExternalID != "v2" {
		t.Fatalf("第 2 次出队 = (%+v, %v)，期望 pool-b 最新批次 v2", gotB, ok)
	}
	gotC, ok := q.dequeue(svc)
	if !ok || gotC.key != "pool-c" {
		t.Fatalf("第 3 次出队 = (%+v, %v)，期望 pool-c", gotC, ok)
	}
	if extra, ok := q.dequeue(svc); ok {
		t.Fatalf("队列应已空，却出队 %+v", extra)
	}
}

// TestReconcileMorePoolsThanLimitFairness：活跃托管池数超过并发上限（maxReconcilePools = 8）时，去重 FIFO 队列确保
// 8 个 worker 被占满时，先排队等待的池（p08）严格先于后入队的池（p09）拿到空槽并完成取消与收敛。
func TestReconcileMorePoolsThanLimitFairness(t *testing.T) {
	h := newHarness(t)
	blockerTags := make(map[string]bool, maxReconcilePools)
	for i := range maxReconcilePools {
		key := fmt.Sprintf("p%02d", i)
		h.savePool(func(p *Pool) { p.Key = key })
		id := h.addJob(func(s *workflow.Spec) { s.Pool = key })
		h.dispatch()
		blockerTags[h.job(id).tag()] = true
	}

	firstKey := fmt.Sprintf("p%02d", maxReconcilePools)
	secondKey := fmt.Sprintf("p%02d", maxReconcilePools+1)
	h.savePool(func(p *Pool) { p.Key = firstKey })
	firstJob := h.addJob(func(s *workflow.Spec) { s.Pool = firstKey })
	h.dispatch()
	h.savePool(func(p *Pool) { p.Key = secondKey })
	secondJob := h.addJob(func(s *workflow.Spec) { s.Pool = secondKey })
	h.dispatch()

	firstTag, secondTag := h.job(firstJob).tag(), h.job(secondJob).tag()
	for _, id := range []int64{firstJob, secondJob} {
		h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
	}
	h.prov.set(firstTag, Observation{State: StateEnded, End: EndCancelled})
	h.prov.set(secondTag, Observation{State: StateEnded, End: EndCancelled})

	var (
		seenMu  sync.Mutex
		blocked = map[string]bool{}
		picked  = map[string]bool{}
	)
	blockersEntered := make(chan string, maxReconcilePools)
	releaseBlocker := make(chan struct{}, maxReconcilePools)
	waitingOrder := make(chan string, 2)

	h.prov.onObserveTag = func(tag, _ string) {
		if blockerTags[tag] {
			seenMu.Lock()
			first := !blocked[tag]
			blocked[tag] = true
			seenMu.Unlock()
			if first {
				blockersEntered <- tag
				<-releaseBlocker
			}
			return
		}
		if tag == firstTag || tag == secondTag {
			seenMu.Lock()
			first := !picked[tag]
			picked[tag] = true
			seenMu.Unlock()
			if first {
				if tag == firstTag {
					waitingOrder <- firstKey
				} else {
					waitingOrder <- secondKey
				}
			}
		}
	}

	h.svc.cfg.ReconcileInterval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.runReconcile(ctx)
	}()

	// 等前 8 个池全部占满 worker 屏障，确保 p08 与 p09 已按 FIFO 顺序在队列中等待
	for i := range maxReconcilePools {
		select {
		case <-blockersEntered:
		case <-time.After(3 * time.Second):
			cancel()
			close(releaseBlocker)
			<-done
			t.Fatalf("只进入 %d / %d 个阻塞池", i, maxReconcilePools)
		}
	}

	// 只释放 1 个并发槽，先入队的 p08 必须严格先于后入队的 p09 进入 Observe
	releaseBlocker <- struct{}{}
	select {
	case gotFirst := <-waitingOrder:
		if gotFirst != firstKey {
			close(releaseBlocker)
			cancel()
			<-done
			t.Fatalf("首个获得空槽的等待池 = %s，期望先入队的 %s（FIFO 被破坏）", gotFirst, firstKey)
		}
	case <-time.After(3 * time.Second):
		close(releaseBlocker)
		cancel()
		<-done
		t.Fatal("释放空槽后等待池未进入 Observe")
	}

	close(releaseBlocker)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.job(firstJob).State == store.JobCancelled && h.job(secondJob).State == store.JobCancelled {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	gotFirst, gotSecond := h.job(firstJob), h.job(secondJob)
	cancel()
	<-done

	if gotFirst.State != store.JobCancelled || gotSecond.State != store.JobCancelled {
		t.Fatalf("超过并发上限的等待池未收敛：first=%s second=%s", gotFirst.State, gotSecond.State)
	}
}

// TestReconcileCancelTimeoutStillObserves：Cancel 耗尽自身的 ReconcileTimeout 时，Observe 仍拥有独立超时去查询平台，
// 确认构建已结束后正常收敛并释放槽位。
func TestReconcileCancelTimeoutStillObserves(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	s := h.job(id)

	h.exec(`UPDATE jobs SET cancel_requested=true, cancel_reason=$2 WHERE id=$1`, id, store.CancelByUser)
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndCancelled})
	h.prov.onCancel = func(ctx context.Context, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	h.svc.cfg.ReconcileTimeout = 40 * time.Millisecond

	h.reconcile()
	got := h.job(id)
	if got.State != store.JobCancelled || got.Outcome != string(store.OutcomeCancelled) || got.HasToken {
		t.Fatalf("Cancel 超时后 Observe 应使用独立超时收敛终态：job = %+v", got)
	}
	if h.prov.observes != 1 {
		t.Fatalf("observes = %d，期望 1", h.prov.observes)
	}
}

// TestDeleteRefusedWhileInFlight：还有没结束的执行时不能删除池（对账需要它的凭据）。
func TestDeleteRefusedWhileInFlight(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	if err := h.svc.Delete(h.ctx, testPool); !errors.Is(err, ErrInUse) {
		t.Fatalf("err = %v，期望 ErrInUse", err)
	}
	s := h.job(id)
	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndExpired})
	h.exec(`UPDATE ci_managed_pools SET enabled=false`)
	h.reconcile()
	if err := h.svc.Delete(h.ctx, testPool); err != nil {
		t.Fatalf("执行结束之后删除：%v", err)
	}
	if p, err := GetPool(h.ctx, h.db, testPool); err != nil || p != nil {
		t.Fatalf("池仍然存在：%+v，err=%v", p, err)
	}
}

// TestKeepOnFailureNotSubmittedAndReleasedOnRecheck：勾选"失败时保留工作区"的 job 不会被托管派发选中，
// 即使在预留后的提交复核阶段发现 keep_on_failure=true 也会撤销预留，不提交给一次性平台。
func TestKeepOnFailureNotSubmittedAndReleasedOnRecheck(t *testing.T) {
	h := newHarness(t)
	h.savePool()

	normal := h.addJob()
	keep := h.addJob()
	h.exec(`UPDATE jobs SET keep_on_failure=true WHERE id=$1`, keep)

	h.dispatch()
	if h.prov.submitCount() != 1 {
		t.Fatalf("submitCount = %d，期望只提交普通任务（1）", h.prov.submitCount())
	}
	if s := h.job(normal); s.State != store.JobRunning || s.Phase != string(cistore.PhaseQueued) {
		t.Fatalf("普通任务应正常提交：%+v", s)
	}
	keepJob, err := cistore.GetJob(h.ctx, h.db, keep, false)
	if err != nil {
		t.Fatal(err)
	}
	if keepJob.State != store.JobPending || keepJob.AttemptCount != 0 {
		t.Fatalf("keep_on_failure 任务不应被派发到一次性托管池：%+v", keepJob)
	}

	// 提交前复核（unfit）：即使已有预留，发现 keep_on_failure=true 也会撤销预留并写明原因
	recheck := h.addJob()
	res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
	if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != recheck {
		t.Fatalf("预留 recheck：%v %+v", err, res.Claims)
	}
	h.exec(`UPDATE jobs SET keep_on_failure=true WHERE id=$1`, recheck)
	c := res.Claims[0]
	if paused := h.svc.submit(h.ctx, testPool, scheduler.Reservation{JobID: c.Job.ID, AttemptID: c.AttemptID, Epoch: c.Epoch}); paused {
		t.Fatal("撤销预留不应暂停池")
	}
	if h.prov.submitCount() != 1 {
		t.Fatalf("submit 复核不应提交 keep_on_failure 任务：submitCount=%d", h.prov.submitCount())
	}
	recheckJob, err := cistore.GetJob(h.ctx, h.db, recheck, false)
	if err != nil {
		t.Fatal(err)
	}
	if recheckJob.State != store.JobPending || recheckJob.AttemptCount != 0 || recheckJob.Reason == nil || !strings.Contains(*recheckJob.Reason, "不支持失败时保留工作区") {
		t.Fatalf("submit 复核应撤销预留并说明原因：%+v", recheckJob)
	}
}

type retryLogHandler struct {
	onRetry func()
}

func (retryLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h retryLogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "事务重试" && h.onRetry != nil {
		h.onRetry()
	}
	return nil
}
func (h retryLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h retryLogHandler) WithGroup(string) slog.Handler      { return h }

// TestSavePoolRetryPreservesExplicitCredential：savePool 遇到可重试事务错误（40001）回滚后，
// 第二次进入事务必须仍使用调用方显式传入的凭据与最新库记录重新比较，不会因首次误清空 cred 而混用并发写入的账号。
func TestSavePoolRetryPreservesExplicitCredential(t *testing.T) {
	newPool := func(maxConc int) *Pool {
		return &Pool{
			Key: testPool, Provider: testProvider, Enabled: true,
			Platforms: []string{"linux/amd64"}, Capabilities: []string{scheduler.CapServices, scheduler.CapEffects},
			PerJob: store.Resources{CPU: 2, Memory: 8 * gib}, MaxConcurrent: maxConc, Config: []byte(`{"project":"p"}`),
		}
	}

	t.Run("无在途时重试仍写入显式指定的账号", func(t *testing.T) {
		h := newHarness(t)
		if err := h.svc.Save(h.ctx, newPool(2), []byte("acct:a:k1")); err != nil {
			t.Fatal(err)
		}
		var interleaveErr error
		h.db.Log = slog.New(retryLogHandler{onRetry: func() {
			interleaveErr = h.svc.Save(h.ctx, newPool(2), []byte("acct:b:k2"))
		}})
		var tries int
		err := h.svc.Save(h.ctx, newPool(5), []byte("acct:a:k1"), func(pgx.Tx) error {
			tries++
			if tries == 1 {
				return &pgconn.PgError{Code: "40001"}
			}
			return nil
		})
		if err != nil || interleaveErr != nil {
			t.Fatalf("Save err=%v interleaveErr=%v", err, interleaveErr)
		}
		got, err := GetPool(h.ctx, h.db, testPool)
		if err != nil {
			t.Fatal(err)
		}
		rawCred, err := credential(h.ctx, h.db, testMasterKey, testPool)
		if err != nil {
			t.Fatal(err)
		}
		if tries != 2 || got.MaxConcurrent != 5 || string(rawCred) != "acct:a:k1" {
			t.Fatalf("tries=%d max=%d cred=%q，期望 2/5/acct:a:k1", tries, got.MaxConcurrent, string(rawCred))
		}
	})

	t.Run("并发切换为其他账号且有在途执行时重试应拒绝", func(t *testing.T) {
		h := newHarness(t)
		if err := h.svc.Save(h.ctx, newPool(2), []byte("acct:a:k1")); err != nil {
			t.Fatal(err)
		}
		var interleaveErr error
		h.db.Log = slog.New(retryLogHandler{onRetry: func() {
			interleaveErr = h.svc.Save(h.ctx, newPool(2), []byte("acct:b:k2"))
			if interleaveErr == nil {
				h.addJob()
				h.dispatch()
			}
		}})
		var tries int
		err := h.svc.Save(h.ctx, newPool(5), []byte("acct:a:k1"), func(pgx.Tx) error {
			tries++
			if tries == 1 {
				return &pgconn.PgError{Code: "40001"}
			}
			return nil
		})
		if interleaveErr != nil {
			t.Fatalf("interleaveErr=%v", interleaveErr)
		}
		if !errors.Is(err, ErrInUse) || tries != 1 {
			t.Fatalf("跨账号且有在途时重试应返回 ErrInUse：err=%v tries=%d", err, tries)
		}
	})
}

// TestManagedOnlyJobsMatchesPoolSnapshot：重跑预检使用 Service.Pools 返回的真实快照（含 Provider 时限上限），
// 对超过平台时限或只与池同名的 host 任务均不误判为仅能托管执行，与调度 Mismatch 一致。
func TestManagedOnlyJobsMatchesPoolSnapshot(t *testing.T) {
	h := newHarness(t)
	h.prov.maxTimeout = 24 * time.Hour
	h.savePool()

	pools, err := h.svc.Pools(h.ctx)
	if err != nil || len(pools) != 1 {
		t.Fatalf("Pools：%v %+v", err, pools)
	}
	okJob := scheduler.NamedRequirement{
		Name: "ok-oci",
		Req:  scheduler.RequirementsOf(&cistore.Job{Platform: "linux/amd64", Executor: workflow.ExecutorOCI, Spec: workflow.Spec{CPU: 1, MemoryBytes: gib, TimeoutMinutes: 60}}),
	}
	longJob := scheduler.NamedRequirement{
		Name: "too-long",
		Req:  scheduler.RequirementsOf(&cistore.Job{Platform: "linux/amd64", Executor: workflow.ExecutorOCI, Spec: workflow.Spec{CPU: 1, MemoryBytes: gib, TimeoutMinutes: 1440}}),
	}
	hostJob := scheduler.NamedRequirement{
		Name: "same-name-host",
		Req:  scheduler.RequirementsOf(&cistore.Job{Platform: "linux/amd64", Executor: workflow.ExecutorHost, Spec: workflow.Spec{Pool: testPool, CPU: 1, MemoryBytes: gib, TimeoutMinutes: 60}}),
	}
	got, err := scheduler.ManagedOnlyJobs(h.ctx, h.db, pools, []scheduler.NamedRequirement{okJob, longJob, hostJob})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "ok-oci" {
		t.Fatalf("ManagedOnlyJobs = %v，期望只有 [ok-oci]（long=%q host=%q）", got, pools[0].Mismatch(longJob.Req), pools[0].Mismatch(hostJob.Req))
	}
}

// TestReconcileUnknownEndedBackfillsExternalIDAndURL：提交响应丢失进入 unknown 后，
// 若首次按 submit_tag 观察到的构建已经处于终态，对账结束 attempt 时仍须补记 external_id 与 external_url。
func TestReconcileUnknownEndedBackfillsExternalIDAndURL(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	h.prov.submitErr = errors.New("network timeout")
	h.prov.created = true

	id := h.addJob()
	h.dispatch()
	s := h.job(id)
	if s.Phase != string(cistore.PhaseUnknown) || s.ExternalID != "" {
		t.Fatalf("提交结果不明后应为 unknown 且无 external_id：%+v", s)
	}

	h.prov.set(s.tag(), Observation{State: StateEnded, End: EndFailed, Detail: "image pull failed"})
	h.reconcile()

	var extID, extURL, outcome string
	if err := h.db.QueryRow(h.ctx, `SELECT coalesce(external_id, ''), coalesce(external_url, ''), coalesce(outcome, '') FROM attempts WHERE id=$1`, s.AttemptID).
		Scan(&extID, &extURL, &outcome); err != nil {
		t.Fatal(err)
	}
	wantID := "b-" + s.tag()
	wantURL := "https://console.example.com/" + wantID
	if outcome != string(store.OutcomeInfraError) || extID != wantID || extURL != wantURL {
		t.Fatalf("终态对账应补记平台标识与链接：outcome=%q id=%q url=%q，期望 infra_error/%q/%q", outcome, extID, extURL, wantID, wantURL)
	}
}

// TestLateSubmitResponseBackfillsExternalIDAndURL：一次性 Runner 在 Submit 成功回包之前就已经取走任务并完成（Complete），
// 迟到的成功回包不得改变已结束的 attempt/job 结果，但必须把缺失的 external_id 与 external_url 补记到对应 attempt 上。
func TestLateSubmitResponseBackfillsExternalIDAndURL(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()

	var submitTag string
	h.prov.onSubmit = func(_ context.Context, sub Submission) {
		submitTag = sub.Tag
		if err := h.startErr(id); err != nil {
			t.Errorf("开始执行：%v", err)
			return
		}
		if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			runs, err := cistore.LockRunsOfJob(h.ctx, tx, id)
			if err != nil {
				return err
			}
			j, err := cistore.GetJob(h.ctx, tx, id, true)
			if err != nil {
				return err
			}
			return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{
				Outcome: store.OutcomeFailed, ExitCode: 1, Message: "exit status 1",
			}, runs)
		}); err != nil {
			t.Errorf("FinishAttempt：%v", err)
		}
	}

	h.dispatch()
	h.reconcile()

	got := h.job(id)
	var extURL string
	if err := h.db.QueryRow(h.ctx, `SELECT coalesce(external_url, '') FROM attempts WHERE id=$1`, got.AttemptID).Scan(&extURL); err != nil {
		t.Fatal(err)
	}
	wantID := "b-" + submitTag
	wantURL := "https://console.example.com/" + wantID
	if got.State != store.JobFailed || got.Outcome != string(store.OutcomeFailed) || got.ExternalID != wantID || extURL != wantURL {
		t.Fatalf("迟到回包应保留 failed 结果并补齐平台标识与链接：state=%s outcome=%s id=%q url=%q，期望 failed/%q/%q",
			got.State, got.Outcome, got.ExternalID, extURL, wantID, wantURL)
	}
}

// TestProviderInitFailureMarksPoolUnavailableAndReleases：冷启动后若池的 Provider 无法初始化（例如主密钥不匹配），
// poolSnapshot 必须标记池不可用而不是放宽平台时限；超限任务保持 pending 不耗尽重试，重启前遗留的预留也在提交前复核中释放。
func TestProviderInitFailureMarksPoolUnavailableAndReleases(t *testing.T) {
	h := newHarness(t)
	h.prov.maxTimeout = 24 * time.Hour
	h.savePool()

	// 在正常密钥下预留一个任务（模拟重启前尚未提交的预留）
	reservedID := h.addJob()
	res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
	if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != reservedID {
		t.Fatalf("预留：%v %+v", err, res.Claims)
	}

	// 模拟冷启动换了不匹配的 32 字节主密钥
	h.restart()
	h.svc.cfg.MasterKey = []byte("98765432109876543210987654321098")

	pools, err := h.svc.Pools(h.ctx)
	if err != nil || len(pools) != 1 {
		t.Fatalf("Pools：%v %+v", err, pools)
	}
	if why := pools[0].Unusable(); !strings.Contains(why, "初始化 Provider 失败") || !pools[0].StructuralUnavailable {
		t.Fatalf("Provider 初始化失败应标记为结构性不可用：unusable=%q structural=%v", why, pools[0].StructuralUnavailable)
	}
	if row, err := GetPool(h.ctx, h.db, testPool); err != nil || h.svc.Status(h.ctx, row) != pools[0].Unusable() {
		t.Fatalf("Status 应与调度快照 Unusable 一致：status=%q unusable=%q err=%v", h.svc.Status(h.ctx, row), pools[0].Unusable(), err)
	}

	// 超限任务（1440m > 1425m）反复派发：既不被预留也不耗尽重试，且重启前预留被释放回 pending（attempt_count 复原）
	longID := h.addJob(func(s *workflow.Spec) { s.TimeoutMinutes = 1440 })
	for range 3 {
		retryAt, err := h.svc.Dispatch(h.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if retryAt.IsZero() {
			t.Fatal("Provider 初始化失败时应安排恢复检查时间 retryAt")
		}
		h.exec(`UPDATE ci_managed_pools SET paused_until = now() - interval '1 minute' WHERE key=$1`, testPool)
	}

	if h.prov.submitCount() != 0 {
		t.Fatalf("Provider 无法初始化时不应有任何提交：submits=%d", h.prov.submitCount())
	}
	for _, id := range []int64{longID, reservedID} {
		j, err := cistore.GetJob(h.ctx, h.db, id, false)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != store.JobPending || j.AttemptCount != 0 {
			t.Fatalf("job %d 应保持 pending 且 attempt_count=0：state=%s attempts=%d reason=%v", id, j.State, j.AttemptCount, j.Reason)
		}
	}
}

// TestSubmitLockWaitDoesNotConsumeAbsentWindow：提交事务在等池锁期间消耗的时间不能算进平台可见性窗口（submitted_at
// 必须在拿到锁并写下提交意图时以 clock_timestamp() 记录，而不是用事务开始时的 now()）。
func TestSubmitLockWaitDoesNotConsumeAbsentWindow(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	h.svc.cfg.AbsentAfter = 500 * time.Millisecond

	id := h.addJob()
	res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
	if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != id {
		t.Fatalf("预留：%v %+v", err, res.Claims)
	}
	c := res.Claims[0]

	h.prov.submitErr, h.prov.created, h.prov.hidden = errors.New("连接中断"), true, true

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	lockErr := make(chan error, 1)
	go func() {
		lockErr <- h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			if err := store.LockXact(h.ctx, tx, scheduler.PoolLockKey(testPool)); err != nil {
				return err
			}
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	waitLockHeld(t, lockHeld, releaseLock, lockErr)

	submitDone := make(chan struct{})
	go func() {
		defer close(submitDone)
		h.svc.submit(h.ctx, testPool, scheduler.Reservation{JobID: c.Job.ID, AttemptID: c.AttemptID, Epoch: c.Epoch})
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	waiting := false
	for time.Now().Before(waitDeadline) {
		if err := h.db.QueryRow(h.ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE locktype='advisory' AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		)`).Scan(&waiting); err != nil {
			close(releaseLock)
			<-submitDone
			t.Fatalf("查询锁等待：%v（lockErr=%v）", err, <-lockErr)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		close(releaseLock)
		<-submitDone
		t.Fatalf("submit 事务未进入等待池锁状态（lockErr=%v）", <-lockErr)
	}

	// 持锁时长超过 AbsentAfter，确保若用 now() 记录 submitted_at 会立即超出可见性窗口
	time.Sleep(700 * time.Millisecond)
	close(releaseLock)
	if err := <-lockErr; err != nil {
		<-submitDone
		t.Fatal(err)
	}
	<-submitDone

	if n := h.prov.submitCount(); n != 1 {
		t.Fatalf("submitCount = %d，期望 1", n)
	}
	token := h.prov.submits[0].Token
	h.reconcile()

	s := h.job(id)
	if s.State != store.JobRunning || s.Phase != string(cistore.PhaseUnknown) || s.Outcome != "" || s.Attempts != 1 || !h.tokenValid(token) {
		t.Fatalf("等锁后首次对账仍在可见性窗口内，不应按不存在结束重排：%+v tokenValid=%v", s, h.tokenValid(token))
	}
}

// TestMarkStartedLockWaitDoesNotInflateMonthlyUsage：MarkStarted 在取得行锁后用同一次 clock_timestamp()
// 写入 attempts.exec_started_at、jobs.started_at 和 run_reruns.started_at，等锁时间不计入托管池月用量。
func TestMarkStartedLockWaitDoesNotInflateMonthlyUsage(t *testing.T) {
	h := newHarness(t)
	h.savePool(func(p *Pool) {
		p.MaxConcurrent = 2
		p.MonthlyMinutes = 1
	})

	// 先完成一次执行，把当月已用时长固定为 59.5 秒（距离 1 分钟预算还差 0.5 秒）
	first := h.addJob()
	h.dispatch()
	h.start(first)
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(h.ctx, tx, first)
		if err != nil {
			return err
		}
		j, err := cistore.GetJob(h.ctx, tx, first, true)
		if err != nil {
			return err
		}
		return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{Outcome: store.OutcomeSucceeded}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE attempts
		SET exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '1 minute',
			finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '1 minute 59.5 seconds'
		WHERE id=$1`, h.job(first).AttemptID)

	second := h.addJob()
	h.dispatch()

	// 先对 second 加行锁，确认 MarkStarted 进入锁等待后再持续持锁 0.8 秒（超过剩余 0.5 秒预算）
	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	lockErr := make(chan error, 1)
	go func() {
		lockErr <- h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			var locked int64
			if err := tx.QueryRow(h.ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, second).Scan(&locked); err != nil {
				return err
			}
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	waitLockHeld(t, lockHeld, releaseLock, lockErr)

	startErr := make(chan error, 1)
	go func() { startErr <- h.startErr(second) }()

	waitDeadline := time.Now().Add(2 * time.Second)
	waiting := false
	for time.Now().Before(waitDeadline) {
		if err := h.db.QueryRow(h.ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
		)`).Scan(&waiting); err != nil {
			close(releaseLock)
			t.Fatalf("查询锁等待：%v（lockErr=%v, startErr=%v）", err, <-lockErr, <-startErr)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		close(releaseLock)
		t.Fatalf("MarkStarted 事务未进入等待行锁状态（lockErr=%v, startErr=%v）", <-lockErr, <-startErr)
	}

	time.Sleep(800 * time.Millisecond)
	var releaseAt time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT clock_timestamp()`).Scan(&releaseAt); err != nil {
		close(releaseLock)
		t.Fatalf("读取释放锁时间：%v（lockErr=%v, startErr=%v）", err, <-lockErr, <-startErr)
	}
	close(releaseLock)
	if err := <-lockErr; err != nil {
		t.Fatalf("持锁事务：%v（startErr=%v）", err, <-startErr)
	}
	if err := <-startErr; err != nil {
		t.Fatal(err)
	}

	var execStartedAt, jobStartedAt, rerunStartedAt time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT a.exec_started_at, j.started_at, rr.started_at
		FROM jobs j
		JOIN attempts a ON a.id=j.current_attempt_id
		JOIN run_reruns rr ON rr.run_id=j.run_id AND rr.rerun=j.rerun
		WHERE j.id=$1`, second).Scan(&execStartedAt, &jobStartedAt, &rerunStartedAt); err != nil {
		t.Fatal(err)
	}
	if execStartedAt.Before(releaseAt) || jobStartedAt.Before(releaseAt) {
		t.Fatalf("开始时间早于释放锁时刻（把等锁时间算进了执行时长）：exec=%s job=%s release=%s", execStartedAt, jobStartedAt, releaseAt)
	}
	if !execStartedAt.Equal(jobStartedAt) || !execStartedAt.Equal(rerunStartedAt) {
		t.Fatalf("exec_started_at / jobs.started_at / run_reruns.started_at 应写入同一时刻：exec=%s job=%s rerun=%s",
			execStartedAt, jobStartedAt, rerunStartedAt)
	}

	p, err := GetPool(h.ctx, h.db, testPool)
	if err != nil {
		t.Fatal(err)
	}
	if status := h.svc.Status(h.ctx, p); status != "" || p.UsedSeconds >= 60 {
		t.Fatalf("刚开始执行不应因等锁时间触发预算耗尽：used=%.3fs status=%q", p.UsedSeconds, status)
	}
}

// TestFinishAttemptLockWaitDoesNotInvertDuration：结束事务在等 run 锁期间，开始事务才写入 exec_started_at 并提交；
// 结束事务拿到锁后必须使用锁后 clock_timestamp() 写入 finished_at，不能早于 exec_started_at / started_at 导致时长倒挂与月用量少计。
func TestFinishAttemptLockWaitDoesNotInvertDuration(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	id := h.addJob()
	h.dispatch()
	s := h.job(id)

	lockHeld := make(chan struct{})
	releaseStart := make(chan struct{})
	startTxErr := make(chan error, 1)
	go func() {
		startTxErr <- h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			if _, err := cistore.LockRunsOfJob(h.ctx, tx, id); err != nil {
				return err
			}
			close(lockHeld)
			<-releaseStart
			return h.eng.MarkStarted(h.ctx, tx, id, s.AttemptID, s.Epoch)
		})
	}()
	waitLockHeld(t, lockHeld, releaseStart, startTxErr)

	// 在开始事务仍持 run 锁时发起结束事务，使其阻塞在 LockRunsOfJob 上
	finishErr := make(chan error, 1)
	go func() {
		finishErr <- h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			runs, err := cistore.LockRunsOfJob(h.ctx, tx, id)
			if err != nil {
				return err
			}
			j, err := cistore.GetJob(h.ctx, tx, id, true)
			if err != nil {
				return err
			}
			return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{Outcome: store.OutcomeSucceeded}, runs)
		})
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	waiting := false
	for time.Now().Before(waitDeadline) {
		if err := h.db.QueryRow(h.ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
		)`).Scan(&waiting); err != nil {
			close(releaseStart)
			t.Fatalf("查询锁等待：%v（startErr=%v, finishErr=%v）", err, <-startTxErr, <-finishErr)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		close(releaseStart)
		t.Fatalf("FinishAttempt 事务未进入等待 run 锁状态（startErr=%v, finishErr=%v）", <-startTxErr, <-finishErr)
	}

	// 推进时钟一段明显时长后再让开始事务写入 exec_started_at 并提交
	time.Sleep(80 * time.Millisecond)
	close(releaseStart)
	if err := <-startTxErr; err != nil {
		t.Fatalf("开始事务：%v（finishErr=%v）", err, <-finishErr)
	}
	if err := <-finishErr; err != nil {
		t.Fatal(err)
	}

	var execStartedAt, attemptFinishedAt, jobStartedAt, jobFinishedAt, runFinishedAt, rerunStartedAt, rerunFinishedAt time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT a.exec_started_at, a.finished_at, j.started_at, j.finished_at, r.finished_at, rr.started_at, rr.finished_at
		FROM jobs j
		JOIN attempts a ON a.id=j.current_attempt_id
		JOIN runs r ON r.id=j.run_id
		JOIN run_reruns rr ON rr.run_id=j.run_id AND rr.rerun=j.rerun
		WHERE j.id=$1`, id).Scan(&execStartedAt, &attemptFinishedAt, &jobStartedAt, &jobFinishedAt, &runFinishedAt, &rerunStartedAt, &rerunFinishedAt); err != nil {
		t.Fatal(err)
	}
	if attemptFinishedAt.Before(execStartedAt) {
		t.Fatalf("attempt 结束时间倒挂：finished=%s < exec_started=%s", attemptFinishedAt, execStartedAt)
	}
	if jobFinishedAt.Before(jobStartedAt) {
		t.Fatalf("job 结束时间倒挂：finished=%s < started=%s", jobFinishedAt, jobStartedAt)
	}
	if runFinishedAt.Before(jobFinishedAt) || rerunFinishedAt.Before(rerunStartedAt) {
		t.Fatalf("run/rerun 结束时间倒挂：run=%s job=%s rerunFinished=%s rerunStarted=%s",
			runFinishedAt, jobFinishedAt, rerunFinishedAt, rerunStartedAt)
	}
	p, err := GetPool(h.ctx, h.db, testPool)
	if err != nil {
		t.Fatal(err)
	}
	if p.UsedSeconds <= 0 {
		t.Fatalf("正常完成后月用量不应被倒挂夹成 0：used=%.6fs", p.UsedSeconds)
	}
}

// TestProviderInitFailureOverridesTransientUnavailable：即使托管池同时处于暂停或当月预算耗尽状态，
// Provider 初始化失败也必须打上 StructuralUnavailable=true，避免重跑预检在缺少平台时限上限时误判。
func TestProviderInitFailureOverridesTransientUnavailable(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *harness)
	}{
		{
			name: "叠加暂停状态",
			setup: func(h *harness) {
				h.exec(`UPDATE ci_managed_pools SET paused_until = now() + interval '10 minutes', last_error = '429 quota' WHERE key=$1`, testPool)
			},
		},
		{
			name: "叠加预算耗尽状态",
			setup: func(h *harness) {
				h.savePool(func(p *Pool) { p.MonthlyMinutes = 1 })
				doneID := h.addJob()
				h.dispatch()
				h.start(doneID)
				if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
					runs, err := cistore.LockRunsOfJob(h.ctx, tx, doneID)
					if err != nil {
						return err
					}
					j, err := cistore.GetJob(h.ctx, tx, doneID, true)
					if err != nil {
						return err
					}
					return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{Outcome: store.OutcomeSucceeded}, runs)
				}); err != nil {
					h.t.Fatal(err)
				}
				h.exec(`UPDATE attempts
					SET exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '1 minute',
						finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '3 minutes'
					WHERE id=$1`, h.job(doneID).AttemptID)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.prov.maxTimeout = 24 * time.Hour
			h.savePool()
			tt.setup(h)

			// 模拟冷启动主密钥不匹配导致 Provider 初始化失败
			h.restart()
			h.svc.cfg.MasterKey = []byte("fedcba9876543210fedcba9876543210")

			pools, err := h.svc.Pools(h.ctx)
			if err != nil || len(pools) != 1 {
				t.Fatalf("Pools：%v %+v", err, pools)
			}
			if !pools[0].StructuralUnavailable || !strings.Contains(pools[0].Unusable(), "初始化 Provider 失败") {
				t.Fatalf("临时不可用不应掩盖 Provider 初始化失败：structural=%v unusable=%q", pools[0].StructuralUnavailable, pools[0].Unusable())
			}
			row, err := GetPool(h.ctx, h.db, testPool)
			if err != nil {
				t.Fatal(err)
			}
			if status := h.svc.Status(h.ctx, row); status != pools[0].Unusable() {
				t.Fatalf("Status=%q 与 Unusable=%q 不一致", status, pools[0].Unusable())
			}

			// 1440 分钟超过原 24h 平台的 1425 分钟上限；Provider 初始化失败时池结构性不可用，不应被算作仅匹配托管池
			longJob := scheduler.NamedRequirement{
				Name: "long-1440m",
				Req:  scheduler.RequirementsOf(&cistore.Job{Platform: "linux/amd64", Executor: workflow.ExecutorOCI, Spec: workflow.Spec{CPU: 1, MemoryBytes: gib, TimeoutMinutes: 1440}}),
			}
			managedOnly, err := scheduler.ManagedOnlyJobs(h.ctx, h.db, pools, []scheduler.NamedRequirement{longJob})
			if err != nil {
				t.Fatal(err)
			}
			if len(managedOnly) != 0 {
				t.Fatalf("Provider 初始化失败的池不应被静态预检视为可接单：managedOnly=%v", managedOnly)
			}
		})
	}
}

// TestShortMaxTimeoutOverridesTransientUnavailable：Provider 正常初始化但平台最长时限不大于余量（0 < limit <= margin）时，
// 即使叠加暂停或预算耗尽，也必须标记 StructuralUnavailable=true，确保重跑预检不把它当成无限时限的可接单托管池。
func TestShortMaxTimeoutOverridesTransientUnavailable(t *testing.T) {
	limits := []struct {
		name  string
		limit time.Duration
	}{
		{"等于余量", defaultTimeoutMargin},
		{"小于余量", defaultTimeoutMargin - time.Minute},
	}
	transients := []struct {
		name  string
		setup func(h *harness)
	}{
		{
			name: "叠加暂停状态",
			setup: func(h *harness) {
				h.exec(`UPDATE ci_managed_pools SET paused_until = now() + interval '1 hour', last_error = '429 quota' WHERE key=$1`, testPool)
			},
		},
		{
			name: "叠加预算耗尽状态",
			setup: func(h *harness) {
				h.savePool(func(p *Pool) { p.MonthlyMinutes = 1 })
				doneID := h.addJob()
				h.dispatch()
				h.start(doneID)
				if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
					runs, err := cistore.LockRunsOfJob(h.ctx, tx, doneID)
					if err != nil {
						return err
					}
					j, err := cistore.GetJob(h.ctx, tx, doneID, true)
					if err != nil {
						return err
					}
					return h.eng.FinishAttempt(h.ctx, tx, j, engine.AttemptResult{Outcome: store.OutcomeSucceeded}, runs)
				}); err != nil {
					h.t.Fatal(err)
				}
				h.exec(`UPDATE attempts
					SET exec_started_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '1 minute',
						finished_at = (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') + interval '2 minutes'
					WHERE id=$1`, h.job(doneID).AttemptID)
			},
		},
	}
	for _, lt := range limits {
		for _, tr := range transients {
			t.Run(lt.name+"/"+tr.name, func(t *testing.T) {
				h := newHarness(t)
				h.savePool()
				tr.setup(h)

				h.prov.mu.Lock()
				h.prov.maxTimeout = lt.limit
				h.prov.mu.Unlock()

				pools, err := h.svc.Pools(h.ctx)
				if err != nil || len(pools) != 1 {
					t.Fatalf("Pools：%v %+v", err, pools)
				}
				if !pools[0].StructuralUnavailable || !strings.Contains(pools[0].Unusable(), "平台最长时限") {
					t.Fatalf("平台时限不足应标记为结构性不可用：structural=%v unusable=%q", pools[0].StructuralUnavailable, pools[0].Unusable())
				}
				row, err := GetPool(h.ctx, h.db, testPool)
				if err != nil {
					t.Fatal(err)
				}
				if status := h.svc.Status(h.ctx, row); status != pools[0].Unusable() {
					t.Fatalf("Status=%q 与 Unusable=%q 不一致", status, pools[0].Unusable())
				}

				job := scheduler.NamedRequirement{
					Name: "normal-oci",
					Req:  scheduler.RequirementsOf(&cistore.Job{Platform: "linux/amd64", Executor: workflow.ExecutorOCI, Spec: workflow.Spec{CPU: 1, MemoryBytes: gib, TimeoutMinutes: 10}}),
				}
				managedOnly, err := scheduler.ManagedOnlyJobs(h.ctx, h.db, pools, []scheduler.NamedRequirement{job})
				if err != nil {
					t.Fatal(err)
				}
				if len(managedOnly) != 0 {
					t.Fatalf("平台时限不足的池不应被静态预检视为可接单：managedOnly=%v", managedOnly)
				}
			})
		}
	}
}

// TestRejectedPauseAfterJobLockWait：平台拒提在 finishRejected 写暂停时间前等待 job 行锁时，
// paused_until 必须在拿齐锁之后按 clock_timestamp() 计算，避免退避时间被等锁耗尽。
func TestRejectedPauseAfterJobLockWait(t *testing.T) {
	h := newHarness(t)
	h.savePool()
	h.svc.cfg.RejectPause = 150 * time.Millisecond

	id := h.addJob()
	res, err := scheduler.Reserve(h.ctx, h.svc.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: testPool, Max: 1}}, nil, h.svc.prepare)
	if err != nil || len(res.Claims) != 1 || res.Claims[0].Job.ID != id {
		t.Fatalf("预留：%v %+v", err, res.Claims)
	}
	c := res.Claims[0]

	h.prov.submitErr = &RejectedError{Err: errors.New("429 quota exceeded")}

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	lockErr := make(chan error, 1)
	h.prov.onSubmit = func(context.Context, Submission) {
		go func() {
			lockErr <- h.db.Tx(h.ctx, func(tx pgx.Tx) error {
				var locked int64
				if err := tx.QueryRow(h.ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, id).Scan(&locked); err != nil {
					return err
				}
				close(lockHeld)
				<-releaseLock
				return nil
			})
		}()
		select {
		case <-lockHeld:
		case <-time.After(2 * time.Second):
		}
	}

	submitDone := make(chan bool, 1)
	go func() {
		submitDone <- h.svc.submit(h.ctx, testPool, scheduler.Reservation{JobID: c.Job.ID, AttemptID: c.AttemptID, Epoch: c.Epoch})
	}()

	select {
	case <-lockHeld:
	case err := <-lockErr:
		<-submitDone
		t.Fatalf("持锁准备失败：%v", err)
	case paused := <-submitDone:
		t.Fatalf("submit 在进入 onSubmit 持锁前已提前返回（paused=%v）", paused)
	case <-time.After(2 * time.Second):
		close(releaseLock)
		select {
		case err := <-lockErr:
			t.Fatalf("等待持锁就绪超时（lockErr=%v）", err)
		case <-time.After(200 * time.Millisecond):
			t.Fatal("等待持锁就绪超时（持锁协程未退出）")
		}
	}

	waitDeadline := time.Now().Add(2 * time.Second)
	waiting := false
	for time.Now().Before(waitDeadline) {
		if err := h.db.QueryRow(h.ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
		)`).Scan(&waiting); err != nil {
			close(releaseLock)
			<-submitDone
			t.Fatalf("查询锁等待：%v（lockErr=%v）", err, <-lockErr)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		close(releaseLock)
		<-submitDone
		t.Fatalf("finishRejected 未进入等待 job 行锁状态（lockErr=%v）", <-lockErr)
	}

	// 持锁 250ms（大于 RejectPause=150ms），若在等 job 行锁前写 paused_until 则放锁瞬间已过期
	time.Sleep(250 * time.Millisecond)
	var releaseAt time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT clock_timestamp()`).Scan(&releaseAt); err != nil {
		close(releaseLock)
		<-submitDone
		t.Fatalf("读取释放锁时间：%v（lockErr=%v）", err, <-lockErr)
	}
	close(releaseLock)
	if err := <-lockErr; err != nil {
		<-submitDone
		t.Fatal(err)
	}
	paused := <-submitDone
	if !paused {
		t.Fatal("平台拒提应返回 paused=true")
	}

	p, err := GetPool(h.ctx, h.db, testPool)
	if err != nil {
		t.Fatal(err)
	}
	if p.PausedUntil == nil || p.PausedUntil.Before(releaseAt.Add(h.svc.cfg.RejectPause)) {
		t.Fatalf("暂停到期时间丢失了等锁时长：pausedUntil=%v releaseAt=%v want>=%v",
			p.PausedUntil, releaseAt, releaseAt.Add(h.svc.cfg.RejectPause))
	}
}
