package ai

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const sweepBatch = 100

func (s *Service) RunSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Sweep(ctx); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Warn("AI 审计清道夫执行失败", "err", err)
			}
		}
	}
}

func (s *Service) Sweep(ctx context.Context) error {
	now := s.now()
	debouncing, err := store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE state='debouncing' AND debounce_until <= $1 ORDER BY id LIMIT $2`, now, sweepBatch)
	if err != nil {
		return err
	}
	waiting, err := store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs
		WHERE state='waiting_ci' AND id > $1 ORDER BY id LIMIT $2`, s.waitingAfter.Load(), sweepBatch)
	if err != nil {
		return err
	}
	for _, id := range append(debouncing, waiting...) {
		if err := s.advanceCIGate(ctx, id); err != nil {
			return err
		}
	}
	var after int64
	if len(waiting) == sweepBatch {
		after = waiting[len(waiting)-1]
	}
	s.waitingAfter.Store(after)
	expired, err := store.QueryIDs(ctx, s.db, `SELECT r.id FROM ai_review_runs r
		JOIN ai_review_attempts a ON a.id = r.current_attempt_id
		WHERE r.state = 'running'
		  AND ((a.phase = $1 AND a.bind_deadline <= $3)
		    OR (a.phase = $2 AND a.execution_deadline <= $3))
		ORDER BY r.id LIMIT $4`, PhaseStarting, PhaseRunning, now, sweepBatch)
	if err != nil {
		return err
	}
	for _, id := range expired {
		if err := s.reclaimExpired(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) advanceCIGate(ctx context.Context, runID int64) error {
	now := s.now()
	changed := false
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		changed = false
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs
			WHERE id=$1 AND (state='waiting_ci' OR (state='debouncing' AND debounce_until <= $2)) FOR UPDATE`, runID, now))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		gate, err := s.evaluateCIGate(ctx, tx, run.RepoID, run.PRNumber, run.HeadSHA, run.BaseRef, run.TriggerMode, run.FastChecks, false)
		if err != nil {
			return err
		}
		switch gate {
		case ciGateWaiting:
			if run.State == StateWaitingCI {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='waiting_ci', updated_at=$2 WHERE id=$1`, run.ID, now); err != nil {
				return err
			}
			changed = true
			return s.enqueueCheckRun(ctx, tx, run.ID)
		case ciGateFailed:
			reason := "前置 CI 未通过"
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='cancelled', state_reason=$2, finished_at=$3, updated_at=$3 WHERE id=$1`,
				run.ID, reason, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			if run.PRNumber > 0 {
				if err := s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, false); err != nil {
					return err
				}
			}
			changed = true
			return s.notifyCancelledTx(ctx, tx, run.signal(reason))
		default:
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='ready', ready_at=$2, updated_at=$2 WHERE id=$1`, run.ID, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			changed = true
			return s.notifyReadyTx(ctx, tx, run.signal(""))
		}
	})
	if err != nil {
		return err
	}
	if changed {
		s.hub.KickOutbox()
	}
	return nil
}

func (s *Service) reclaimExpired(ctx context.Context, runID int64) error {
	now := s.now()
	changed := false
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		changed = false
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs
			WHERE id=$1 AND state='running' AND current_attempt_id IS NOT NULL FOR UPDATE`, runID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var (
			phase  string
			bindDL time.Time
			execDL time.Time
		)
		if err := tx.QueryRow(ctx, `SELECT phase, bind_deadline, execution_deadline FROM ai_review_attempts WHERE id=$1 FOR UPDATE`,
			*run.CurrentAttemptID).Scan(&phase, &bindDL, &execDL); err != nil {
			return err
		}
		timedOut := (phase == PhaseStarting && !bindDL.After(now)) || (phase == PhaseRunning && !execDL.After(now))
		if !timedOut {
			return nil
		}
		reason := "云端审计会话绑定超时"
		if phase == PhaseRunning {
			reason = "云端审计会话执行超时"
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts SET phase=$2, outcome_reason=$3, finished_at=$4 WHERE id=$1`,
			*run.CurrentAttemptID, PhaseTimedOut, reason, now); err != nil {
			return err
		}
		if run.LostCount < run.LostRetries {
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs
				SET state='ready', state_reason=$2, lost_count=lost_count+1, ready_at=$3, updated_at=$3
				WHERE id=$1`, run.ID, reason, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			changed = true
			return s.notifyReadyTx(ctx, tx, run.signal(reason))
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs
			SET state='failed', state_reason=$2, finished_at=$3, updated_at=$3
			WHERE id=$1`, run.ID, reason, now); err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		changed = true
		if run.PRNumber > 0 {
			return s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, false)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if changed {
		s.hub.KickOutbox()
	}
	return nil
}
