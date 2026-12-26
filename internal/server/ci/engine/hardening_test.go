package engine

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestReuseByActionKeySkipsUncacheableAndEffectingJobs(t *testing.T) {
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

	var reused bool
	e.tx(func(tx pgx.Tx) error {
		run, err := cistore.GetRun(e.ctx, tx, runID, false)
		if err != nil {
			return err
		}
		j, err := cistore.GetJob(e.ctx, tx, target, true)
		if err != nil {
			return err
		}
		reused, err = e.eng.reuseByActionKey(e.ctx, tx, run, j, []*cistore.Job{j})
		return err
	})
	if reused {
		t.Fatal("不应跟随未开启缓存或带副作用的同 key job")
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
