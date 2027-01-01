package engine

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestAdvanceRunSkipsUncacheableAndEffectingJobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	runID := e.newRun(runOpts{})
	key := "same-action-key"
	uncache := e.addJob(runID, jobOpts{key: "u", state: store.JobRunning})
	effect := e.addJob(runID, jobOpts{key: "f", state: store.JobRunning, effects: true})
	target := e.addJob(runID, jobOpts{key: "t", state: store.JobWaiting})
	e.exec(`UPDATE jobs SET action_key=$2, spec='{"cache":false}'::jsonb WHERE id=$1`, uncache, key)
	e.exec(`UPDATE jobs SET action_key=$2, effects=true, spec='{"cache":true}'::jsonb WHERE id=$1`, effect, key)
	e.exec(`UPDATE jobs SET action_key=$2, spec='{"cache":true}'::jsonb WHERE id=$1`, target, key)

	e.advance(runID)
	got := e.wantJobState(target, store.JobPending)
	if got.Follows != nil {
		t.Fatalf("不应跟随未开启缓存或带副作用的同 key job：follows=%d", *got.Follows)
	}
}

func TestFinishAttemptRejectsNonRunningAndRepeatedPublish(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	t.Run("非 running 普通 job 返回 ErrStale", func(t *testing.T) {
		t.Parallel()
		e := e.sub(t)
		runID := e.newRun(runOpts{})
		jID := e.addJob(runID, jobOpts{key: "b", state: store.JobPending})

		for _, res := range []AttemptResult{
			{Outcome: store.OutcomeSucceeded},
			{Outcome: store.OutcomeInfraError, ErrClass: "infra.lost"},
		} {
			err := e.db.Tx(e.ctx, func(tx pgx.Tx) error {
				runs, err := cistore.LockRunsOfJob(e.ctx, tx, jID)
				if err != nil {
					return err
				}
				j, err := cistore.GetJob(e.ctx, tx, jID, true)
				if err != nil {
					return err
				}
				return e.eng.FinishAttempt(e.ctx, tx, j, res, runs)
			})
			if !errors.Is(err, ErrStale) {
				t.Fatalf("对 pending 普通 job 调用 FinishAttempt(%s) = %v，期望 ErrStale", res.Outcome, err)
			}
		}
		e.wantJobState(jID, store.JobPending)
	})

	t.Run("pending 及已终态 publish job 返回 ErrStale", func(t *testing.T) {
		t.Parallel()
		e := e.sub(t)
		runID := e.newRun(runOpts{})
		jID := e.addJob(runID, jobOpts{key: "pub", kind: workflow.JobKindPublish, state: store.JobPending})

		finish := func(res AttemptResult) error {
			return e.db.Tx(e.ctx, func(tx pgx.Tx) error {
				runs, err := cistore.LockRunsOfJob(e.ctx, tx, jID)
				if err != nil {
					return err
				}
				j, err := cistore.GetJob(e.ctx, tx, jID, true)
				if err != nil {
					return err
				}
				return e.eng.FinishAttempt(e.ctx, tx, j, res, runs)
			})
		}

		if err := finish(AttemptResult{Outcome: store.OutcomeCancelled}); !errors.Is(err, ErrStale) {
			t.Fatalf("对 pending publish job 调用 FinishAttempt = %v，期望 ErrStale", err)
		}
		e.wantJobState(jID, store.JobPending)

		e.exec(`UPDATE jobs SET state='running', started_at=now() WHERE id=$1`, jID)
		if err := finish(AttemptResult{Outcome: store.OutcomeSucceeded}); err != nil {
			t.Fatalf("首次结束 running publish job 失败：%v", err)
		}
		e.wantJobState(jID, store.JobSucceeded)

		if err := finish(AttemptResult{Outcome: store.OutcomeFailed, Message: "晚到失败"}); !errors.Is(err, ErrStale) {
			t.Fatalf("对已终态 publish job 重复调用 FinishAttempt = %v，期望 ErrStale", err)
		}
		e.wantJobState(jID, store.JobSucceeded)
	})
}

func TestFollowSameKeyRespectsPoolAndResources(t *testing.T) {
	t.Parallel()
	const gib = int64(1 << 30)
	tests := []struct {
		name       string
		leaderSpec workflow.Spec
		followSpec workflow.Spec
		running    bool
		wantFollow bool
	}{
		{
			name:       "pending 目标不同 pool 不跟随",
			leaderSpec: workflow.Spec{Cache: true, Pool: "gpu", CPU: 2, MemoryBytes: 2 * gib},
			followSpec: workflow.Spec{Cache: true, Pool: "default", CPU: 2, MemoryBytes: 2 * gib},
			wantFollow: false,
		},
		{
			name:       "pending 目标 CPU 更高不跟随",
			leaderSpec: workflow.Spec{Cache: true, CPU: 8, MemoryBytes: 2 * gib},
			followSpec: workflow.Spec{Cache: true, CPU: 2, MemoryBytes: 2 * gib},
			wantFollow: false,
		},
		{
			name:       "pending 目标内存更高不跟随",
			leaderSpec: workflow.Spec{Cache: true, CPU: 2, MemoryBytes: 16 * gib},
			followSpec: workflow.Spec{Cache: true, CPU: 2, MemoryBytes: 2 * gib},
			wantFollow: false,
		},
		{
			name:       "pending 目标同 pool 且资源不高于当前 job 可跟随",
			leaderSpec: workflow.Spec{Cache: true, Pool: "fast", CPU: 2, MemoryBytes: 2 * gib},
			followSpec: workflow.Spec{Cache: true, Pool: "fast", CPU: 4, MemoryBytes: 4 * gib},
			wantFollow: true,
		},
		{
			name:       "running 目标即使不同 pool 与更高资源也可跟随",
			leaderSpec: workflow.Spec{Cache: true, Pool: "gpu", CPU: 16, MemoryBytes: 64 * gib},
			followSpec: workflow.Spec{Cache: true, Pool: "default", CPU: 1, MemoryBytes: gib},
			running:    true,
			wantFollow: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			run1 := e.newRun(runOpts{})
			leader := e.addJob(run1, jobOpts{spec: tt.leaderSpec, input: tt.name})
			e.advance(run1)
			if tt.running {
				e.claim(leader)
			} else {
				e.wantJobState(leader, store.JobPending)
			}

			run2 := e.newRun(runOpts{})
			follower := e.addJob(run2, jobOpts{spec: tt.followSpec, input: tt.name})
			e.advance(run2)
			if tt.wantFollow {
				got := e.wantJobState(follower, store.JobWaiting)
				if got.Follows == nil || *got.Follows != leader {
					t.Fatalf("应跟随 job %d，实际 follows=%v", leader, got.Follows)
				}
				return
			}
			got := e.wantJobState(follower, store.JobPending)
			if got.Follows != nil {
				t.Fatalf("不应跟随不可调度目标 job %d，实际 follows=%d", leader, *got.Follows)
			}
		})
	}
}

func TestFinishAttemptRetryClearsStartedAt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	runID := e.newRun(runOpts{})
	jID := e.addJob(runID, jobOpts{key: "b", state: store.JobPending})
	_ = e.claim(jID)
	e.exec(`UPDATE jobs SET started_at=now() WHERE id=$1`, jID)

	e.tx(func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(e.ctx, tx, jID)
		if err != nil {
			return err
		}
		j, err := cistore.GetJob(e.ctx, tx, jID, true)
		if err != nil {
			return err
		}
		return e.eng.FinishAttempt(e.ctx, tx, j, AttemptResult{
			Outcome:  store.OutcomeInfraError,
			ErrClass: "infra.network",
			Message:  "transient",
		}, runs)
	})

	var started bool
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state, started_at IS NOT NULL FROM jobs WHERE id=$1`, jID).Scan(&state, &started); err != nil {
		t.Fatal(err)
	}
	if state != string(store.JobPending) || started {
		t.Fatalf("infra 重试回到 pending 后应清空 started_at：state=%s started=%v", state, started)
	}
}
