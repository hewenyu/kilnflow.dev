package ai

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type timeVal = time.Time

func seconds(n int) time.Duration {
	return time.Duration(n) * time.Second
}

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
	debouncing, err := store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE state=$1 AND debounce_until <= $2 ORDER BY id LIMIT 100`, StateDebouncing, now)
	if err != nil {
		return err
	}
	for _, id := range debouncing {
		if err := s.advanceDebouncing(ctx, id); err != nil {
			return err
		}
	}
	waiting, err := store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE state=$1 ORDER BY id LIMIT 100`, StateWaitingCI)
	if err != nil {
		return err
	}
	for _, id := range waiting {
		if _, err := s.advanceWaitingCI(ctx, id); err != nil {
			return err
		}
	}
	expired, err := store.QueryIDs(ctx, s.db, `SELECT r.id FROM ai_review_runs r
		JOIN ai_review_attempts a ON a.id = r.current_attempt_id
		WHERE r.state = $1
		  AND ((a.phase = $2 AND a.bind_deadline <= $4)
		    OR (a.phase = $3 AND a.execution_deadline <= $4))
		ORDER BY r.id LIMIT 100`, StateRunning, PhaseStarting, PhaseRunning, now)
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

func (s *Service) advanceDebouncing(ctx context.Context, runID int64) error {
	now := s.now()
	var (
		readySig  *RunSignal
		cancelSig *RunSignal
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, runID))
		if errors.Is(err, ErrNotFound) || run.State != StateDebouncing {
			return nil
		}
		if err != nil {
			return err
		}
		if run.DebounceUntil != nil && run.DebounceUntil.After(now) {
			return nil
		}
		gate, err := s.evaluateCIGate(ctx, tx, run.RepoID, run.PRNumber, run.HeadSHA, run.BaseRef, run.TriggerMode, run.FastChecks)
		if err != nil {
			return err
		}
		switch gate {
		case ciGateWaiting:
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, updated_at=$3 WHERE id=$1`, run.ID, StateWaitingCI, now); err != nil {
				return err
			}
			return s.enqueueCheckRun(ctx, tx, run.ID)
		case ciGateFailed:
			reason := "前置 CI 未通过"
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4 WHERE id=$1`,
				run.ID, StateCancelled, reason, now); err != nil {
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
			sig := run.signal(reason)
			cancelSig = &sig
			return nil
		default:
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, ready_at=$3, updated_at=$3 WHERE id=$1`, run.ID, StateReady, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			sig := run.signal("")
			readySig = &sig
			return nil
		}
	})
	if err != nil {
		return err
	}
	if readySig != nil {
		s.hub.All()
		s.notifyReady(ctx, *readySig)
	}
	if cancelSig != nil {
		s.hub.All()
		s.notifyCancelled(ctx, *cancelSig)
	}
	return nil
}

func (s *Service) reclaimExpired(ctx context.Context, runID int64) error {
	now := s.now()
	var readySig *RunSignal
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, runID))
		if errors.Is(err, ErrNotFound) || run.State != StateRunning || run.CurrentAttemptID == nil {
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
				SET state=$2, state_reason=$3, lost_count=lost_count+1, ready_at=$4, updated_at=$4
				WHERE id=$1`, run.ID, StateReady, reason, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			sig := run.signal(reason)
			readySig = &sig
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs
			SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4
			WHERE id=$1`, run.ID, StateFailed, reason, now); err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		if run.PRNumber > 0 {
			return s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, false)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.hub.All()
	if readySig != nil {
		s.notifyReady(ctx, *readySig)
	}
	return nil
}
