package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func (s *Service) OnCIVerificationChanged(ctx context.Context, repoID int64, pr int, headSHA string) error {
	if pr <= 0 {
		return nil
	}
	var ids []int64
	var err error
	if headSHA != "" {
		ids, err = store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND head_sha=$3 AND state='waiting_ci' ORDER BY id`,
			repoID, pr, headSHA)
	} else {
		ids, err = store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND state='waiting_ci' ORDER BY id`,
			repoID, pr)
	}
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.advanceWaitingCI(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) advanceWaitingCI(ctx context.Context, runID int64) (bool, error) {
	now := s.now()
	changed := false
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, runID))
		if errors.Is(err, ErrNotFound) || run.State != StateWaitingCI {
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
		case ciGateReady:
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='ready', ready_at=$2, updated_at=$2 WHERE id=$1`, run.ID, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			if err := s.notifyReadyTx(ctx, tx, run.signal("")); err != nil {
				return err
			}
			changed = true
		case ciGateFailed:
			reason := "前置 CI 未通过"
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='cancelled', state_reason=$2, finished_at=$3, updated_at=$3 WHERE id=$1`,
				run.ID, reason, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			if err := s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, false); err != nil {
				return err
			}
			if err := s.notifyCancelledTx(ctx, tx, run.signal(reason)); err != nil {
				return err
			}
			changed = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if changed {
		s.hub.KickOutbox()
	}
	return changed, nil
}

func (s *Service) CancelPullRequest(ctx context.Context, repoID int64, pr int, reason string) error {
	if pr <= 0 {
		return nil
	}
	return s.supersedeGroup(ctx, repoID, s.GroupKeyForPR(pr), 0, reason)
}

func (s *Service) CancelRun(ctx context.Context, runID int64, actor, reason string) (*Run, error) {
	if reason == "" {
		reason = "已取消"
	}
	if actor != "" {
		reason = fmt.Sprintf("%s（%s）", reason, actor)
	}
	orig, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var updated *Run
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		if orig.GroupKey != "" {
			if err := store.LockXact(ctx, tx, groupLockKey(orig.RepoID, orig.GroupKey)); err != nil {
				return err
			}
		}
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, runID))
		if err != nil {
			return err
		}
		if !isOpenState(run.State) {
			return ErrInvalidStat
		}
		if run.CurrentAttemptID != nil {
			if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts SET phase=$2, outcome_reason=$3, finished_at=$4 WHERE id=$1 AND phase IN ($5,$6)`,
				*run.CurrentAttemptID, PhaseCancelled, reason, now, PhaseStarting, PhaseRunning); err != nil {
				return err
			}
		}
		updated, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs SET state='cancelled', state_reason=$2, finished_at=$3, updated_at=$3 WHERE id=$1 RETURNING `+runSelectCols,
			runID, reason, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, runID); err != nil {
			return err
		}
		if updated.PRNumber > 0 {
			if err := s.outbox.PRVerified(ctx, tx, updated.RepoID, updated.PRNumber, false); err != nil {
				return err
			}
		}
		return s.notifyCancelledTx(ctx, tx, updated.signal(reason))
	})
	if err != nil {
		return nil, err
	}
	s.hub.KickOutbox()
	return updated, nil
}

func (s *Service) Rerun(ctx context.Context, req RerunRequest) (*Run, error) {
	if req.RunID <= 0 {
		return nil, ErrInvalidArg
	}
	orig, err := s.GetRun(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	if !isTerminalState(orig.State) {
		return nil, ErrInvalidStat
	}
	if orig.ConfigError != "" {
		return nil, fmt.Errorf("%w：配置错误的审计记录不能直接重跑", ErrInvalidArg)
	}
	if strings.TrimSpace(orig.Instructions) == "" {
		return nil, fmt.Errorf("%w：审计说明已清理或为空，不能重跑", ErrInvalidArg)
	}
	if s.driver(orig.Provider) == nil {
		return nil, fmt.Errorf("%w：未注册的云端审计驱动 %q", ErrInvalidArg, orig.Provider)
	}
	if req.DeliveryID != "" {
		if dup, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE family_id=$1 AND delivery_id=$2`,
			orig.FamilyID, req.DeliveryID)); err == nil {
			return dup, nil
		}
	}
	now := s.now()
	var created *Run
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		if orig.GroupKey != "" {
			if err := store.LockXact(ctx, tx, groupLockKey(orig.RepoID, orig.GroupKey)); err != nil {
				return err
			}
			if orig.PRNumber > 0 {
				var latestSHA string
				err := tx.QueryRow(ctx, `SELECT head_sha FROM ai_review_runs WHERE repo_id=$1 AND group_key=$2 ORDER BY id DESC LIMIT 1`,
					orig.RepoID, orig.GroupKey).Scan(&latestSHA)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if latestSHA != "" && latestSHA != orig.HeadSHA {
					return fmt.Errorf("%w：PR 已有更新的提交，不能重跑旧提交的审计", ErrInvalidStat)
				}
			}
			if err := s.supersedeGroupTx(ctx, tx, orig.RepoID, orig.GroupKey, 0, "已被重跑取代"); err != nil {
				return err
			}
		}
		if req.DeliveryID != "" {
			if dup, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE family_id=$1 AND delivery_id=$2`,
				orig.FamilyID, req.DeliveryID)); err == nil {
				created = dup
				return nil
			}
		}
		var delivery *string
		if req.DeliveryID != "" {
			delivery = &req.DeliveryID
		}
		created, err = scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
			repo_id, repo_name, provider, model, trigger_source, sender,
			pr_number, head_ref, head_sha, base_ref, base_sha, family_id, delivery_id, group_key, rerun_of,
			trigger_mode, fast_checks, debounce_seconds, max_concurrency,
			bind_timeout_seconds, timeout_seconds, lost_retries,
			rules_commit, rules_digest, instructions, allowed_repos,
			state, ready_at, updated_at
		) VALUES (
			$1,$2,$3,$4,'rerun',$5,
			$6,$7,$8,$9,$10,$11,$12,$13,$14,
			$15,$16,0,$17,
			$18,$19,$20,
			$21,$22,$23,$24,
			'ready',$25,$25
		) RETURNING `+runSelectCols,
			orig.RepoID, orig.RepoName, orig.Provider, orig.Model, req.Actor,
			orig.PRNumber, orig.HeadRef, orig.HeadSHA, orig.BaseRef, orig.BaseSHA, orig.FamilyID, delivery, orig.GroupKey, orig.ID,
			orig.TriggerMode, orig.FastChecks, orig.MaxConcurrency,
			orig.BindTimeoutSeconds, orig.TimeoutSeconds, orig.LostRetries,
			orig.RulesCommit, orig.RulesDigest, orig.Instructions, orig.AllowedRepos,
			now,
		))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, created.ID); err != nil {
			return err
		}
		return s.notifyReadyTx(ctx, tx, created.signal(""))
	})
	if err != nil {
		return nil, err
	}
	s.hub.KickOutbox()
	return created, nil
}

func (s *Service) supersedeGroup(ctx context.Context, repoID int64, groupKey string, keepID int64, reason string) error {
	if groupKey == "" {
		return nil
	}
	changed := false
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := store.LockXact(ctx, tx, groupLockKey(repoID, groupKey)); err != nil {
			return err
		}
		n, err := s.supersedeGroupTxCount(ctx, tx, repoID, groupKey, keepID, reason)
		changed = n > 0
		return err
	})
	if err != nil {
		return err
	}
	if changed {
		s.hub.KickOutbox()
	}
	return nil
}

func (s *Service) supersedeGroupTx(ctx context.Context, tx pgx.Tx, repoID int64, groupKey string, keepID int64, reason string) error {
	_, err := s.supersedeGroupTxCount(ctx, tx, repoID, groupKey, keepID, reason)
	return err
}

func (s *Service) supersedeGroupTxCount(ctx context.Context, tx pgx.Tx, repoID int64, groupKey string, keepID int64, reason string) (int, error) {
	if groupKey == "" {
		return 0, nil
	}
	now := s.now()
	rows, err := tx.Query(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs
		WHERE repo_id=$1 AND group_key=$2 AND id<>$3 AND state IN ('debouncing','waiting_ci','ready','running')
		FOR UPDATE`, repoID, groupKey, keepID)
	if err != nil {
		return 0, err
	}
	var open []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		open = append(open, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, r := range open {
		if r.CurrentAttemptID != nil {
			if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts SET phase=$2, outcome_reason=$3, finished_at=$4 WHERE id=$1 AND phase IN ($5,$6)`,
				*r.CurrentAttemptID, PhaseCancelled, reason, now, PhaseStarting, PhaseRunning); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state='cancelled', state_reason=$2, finished_at=$3, updated_at=$3 WHERE id=$1`,
			r.ID, reason, now); err != nil {
			return 0, err
		}
		if err := s.enqueueCheckRun(ctx, tx, r.ID); err != nil {
			return 0, err
		}
		if err := s.notifyCancelledTx(ctx, tx, r.signal(reason)); err != nil {
			return 0, err
		}
	}
	return len(open), nil
}
