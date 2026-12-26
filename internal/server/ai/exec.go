package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/release"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type AcquireRequest struct {
	Provider       string
	RepoFilter     string
	IdempotencyKey string
	EnvironmentID  string
}

type AcquireResult struct {
	Action            string
	Run               *Run
	Attempt           *Attempt
	TaskBrief         string
	BindDeadline      time.Time
	ExecutionDeadline time.Time
}

type BindRequest struct {
	RunID         int64
	Epoch         int64
	SessionID     string
	SessionURL    string
	EnvironmentID string
}

type StatusResult struct {
	RunID       int64
	Epoch       int64
	State       string
	Phase       string
	Cancelled   bool
	StateReason string
}

type SubmitRequest struct {
	RunID      int64
	Epoch      int64
	Outcome    string
	ReportJSON []byte
	Reason     string
	RawOutput  string
}

type SubmitResult struct {
	Run      *Run
	Replayed bool
}

const readyForAcquire = ` FROM ai_review_runs r
	WHERE r.state = 'ready'
	  AND ($1 = '' OR lower(r.repo_name) = lower($1))
	  AND ($2 = '' OR r.provider = $2)
	  AND ($3 = '' OR NOT EXISTS (SELECT 1 FROM ai_review_attempts a WHERE a.run_id=r.id AND a.idempotency_key=$3))
	  AND (SELECT count(*) FROM ai_review_runs r2 WHERE r2.repo_id = r.repo_id AND r2.state = 'running') < r.max_concurrency`

func (s *Service) AcquireNext(ctx context.Context, req AcquireRequest) (*AcquireResult, error) {
	repoFilter := strings.TrimSpace(req.RepoFilter)
	provider := strings.TrimSpace(req.Provider)
	var out *AcquireResult
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		out = nil
		if req.IdempotencyKey != "" {
			if err := store.LockXact(ctx, tx, "kiln:ai-acquire:"+req.IdempotencyKey); err != nil {
				return err
			}
			res, err := replayAcquireTx(ctx, tx, req.IdempotencyKey, provider, repoFilter)
			if err != nil || res != nil {
				out = res
				return err
			}
		}
		var candRepoID int64
		err := tx.QueryRow(ctx, `SELECT r.repo_id`+readyForAcquire+`
			ORDER BY r.ready_at ASC NULLS FIRST, r.id ASC LIMIT 1`, repoFilter, provider, req.IdempotencyKey).Scan(&candRepoID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var lockedRepoID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM repos WHERE id=$1 FOR UPDATE`, candRepoID).Scan(&lockedRepoID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+readyForAcquire+` AND r.repo_id = $4
			ORDER BY r.ready_at ASC NULLS FIRST, r.id ASC
			FOR UPDATE SKIP LOCKED LIMIT 1`, repoFilter, provider, req.IdempotencyKey, lockedRepoID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		run.Epoch++
		run.AttemptCount++
		run.State = StateRunning
		now := s.now()
		brief := renderTaskBrief(run)
		bindDL := now.Add(time.Duration(run.BindTimeoutSeconds) * time.Second)
		execDL := now.Add(time.Duration(run.TimeoutSeconds) * time.Second)
		att, err := scanAttempt(tx.QueryRow(ctx, `INSERT INTO ai_review_attempts (
			run_id, number, epoch, idempotency_key, environment_id,
			task_brief, phase, bind_deadline, execution_deadline, started_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING `+attemptSelectCols,
			run.ID, run.AttemptCount, run.Epoch, req.IdempotencyKey, req.EnvironmentID,
			brief, PhaseStarting, bindDL, execDL, now,
		))
		if err != nil {
			return err
		}
		run, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs
			SET state='running', state_reason='', epoch=$2, attempt_count=$3, current_attempt_id=$4, updated_at=$5
			WHERE id=$1
			RETURNING `+runSelectCols,
			run.ID, run.Epoch, run.AttemptCount, att.ID, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		out = acquireResult("start_new", run, att)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return &AcquireResult{Action: "idle"}, nil
	}
	if out.Action == "start_new" {
		s.hub.KickOutbox()
	}
	return out, nil
}

func replayAcquireTx(ctx context.Context, tx pgx.Tx, idemKey, provider, repoFilter string) (*AcquireResult, error) {
	run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs r
		WHERE r.state='running' AND ($2='' OR r.provider=$2) AND ($3='' OR lower(r.repo_name)=lower($3))
		  AND EXISTS (SELECT 1 FROM ai_review_attempts a WHERE a.id=r.current_attempt_id AND a.idempotency_key=$1 AND a.epoch=r.epoch)
		ORDER BY r.current_attempt_id DESC LIMIT 1 FOR UPDATE`, idemKey, provider, repoFilter))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	att, err := scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptSelectCols+` FROM ai_review_attempts WHERE id=$1`, run.CurrentAttemptID))
	if err != nil {
		return nil, err
	}
	return acquireResult("resume", run, att), nil
}

func acquireResult(action string, run *Run, att *Attempt) *AcquireResult {
	return &AcquireResult{
		Action:            action,
		Run:               run,
		Attempt:           att,
		TaskBrief:         att.TaskBrief,
		BindDeadline:      att.BindDeadline,
		ExecutionDeadline: att.ExecutionDeadline,
	}
}

func (s *Service) BindSession(ctx context.Context, req BindRequest) (*Attempt, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	sessionURL := strings.TrimSpace(req.SessionURL)
	if req.RunID <= 0 || req.Epoch <= 0 || sessionID == "" {
		return nil, ErrInvalidArg
	}
	if sessionURL != "" && !release.SafeWebURL(sessionURL) {
		return nil, fmt.Errorf("%w：session_url 必须是有效的 http/https 地址", ErrInvalidArg)
	}
	now := s.now()
	var att *Attempt
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, req.RunID))
		if err != nil {
			return err
		}
		if run.Epoch != req.Epoch || run.State != StateRunning {
			return ErrStaleEpoch
		}
		att, err = scanAttempt(tx.QueryRow(ctx, `UPDATE ai_review_attempts
			SET session_id=$3,
			    session_url=CASE WHEN $4<>'' THEN $4 ELSE session_url END,
			    environment_id=CASE WHEN $5<>'' THEN $5 ELSE environment_id END,
			    bound_at=coalesce(bound_at, $6),
			    phase=$7
			WHERE run_id=$1 AND epoch=$2
			RETURNING `+attemptSelectCols,
			req.RunID, req.Epoch, sessionID, sessionURL,
			strings.TrimSpace(req.EnvironmentID), now, PhaseRunning,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET started_at=coalesce(started_at, $2), updated_at=$2 WHERE id=$1`, req.RunID, now); err != nil {
			return err
		}
		return s.enqueueCheckRun(ctx, tx, req.RunID)
	})
	if err != nil {
		return nil, err
	}
	s.hub.KickOutbox()
	return att, nil
}

func (s *Service) GetStatus(ctx context.Context, runID, epoch int64) (*StatusResult, error) {
	var st StatusResult
	err := s.db.QueryRow(ctx, `SELECT r.id, r.epoch, r.state, r.state_reason, coalesce(a.phase,'')
		FROM ai_review_runs r LEFT JOIN ai_review_attempts a ON a.id=r.current_attempt_id
		WHERE r.id=$1`, runID).Scan(&st.RunID, &st.Epoch, &st.State, &st.StateReason, &st.Phase)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st.Cancelled = st.State == StateCancelled || (epoch > 0 && (st.Epoch != epoch || st.State != StateRunning))
	return &st, nil
}

func (s *Service) SubmitResult(ctx context.Context, req SubmitRequest) (*SubmitResult, error) {
	if req.RunID <= 0 || req.Epoch <= 0 {
		return nil, ErrInvalidArg
	}
	var (
		parsedReport *aireport.Report
		cleanJSON    []byte
		finalState   string
		attPhase     string
		verdict      string
		reason       string
	)
	switch req.Outcome {
	case "report", "":
		rep, err := aireport.ParseAgent(req.ReportJSON)
		if err != nil {
			return nil, fmt.Errorf("%w：审计报告校验失败：%w", ErrInvalidArg, err)
		}
		parsedReport = rep.Rewrite(aireport.ScrubLocalPaths)
		cleanJSON, err = json.Marshal(parsedReport)
		if err != nil {
			return nil, err
		}
		verdict = parsedReport.Verdict
		if parsedReport.Verdict == aireport.VerdictNoIssues {
			finalState = StateSucceeded
			attPhase = PhaseSucceeded
		} else {
			finalState = StateFailed
			attPhase = PhaseFailed
			reason = parsedReport.Summary
		}
	case "failed":
		finalState = StateFailed
		attPhase = PhaseFailed
		reason = strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "云端审计执行失败"
		}
	default:
		return nil, fmt.Errorf("%w：outcome 只能是 report 或 failed", ErrInvalidArg)
	}

	now := s.now()
	var (
		updated  *Run
		replayed bool
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, req.RunID))
		if err != nil {
			return err
		}
		if run.Epoch != req.Epoch {
			return ErrStaleEpoch
		}
		replayed = false
		if run.State != StateRunning {
			if run.State != finalState {
				return ErrStaleEpoch
			}
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_review_attempts
				WHERE run_id=$1 AND epoch=$2 AND phase=$3 AND outcome_reason=$4
				  AND report IS NOT DISTINCT FROM $5::jsonb)`,
				run.ID, req.Epoch, attPhase, reason, nullableJSON(cleanJSON)).Scan(&replayed); err != nil {
				return err
			}
			if !replayed {
				return ErrStaleEpoch
			}
			updated = run
			return nil
		}
		summary := ""
		if parsedReport != nil {
			summary, _ = renderReviewBody(run, parsedReport)
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts
			SET phase=$3, outcome_reason=$4, verdict=$5, report=$6, raw_output=$7,
			    started_at=coalesce(started_at, $8), finished_at=$8
			WHERE run_id=$1 AND epoch=$2`,
			run.ID, req.Epoch, attPhase, reason, verdict, nullableJSON(cleanJSON), req.RawOutput, now); err != nil {
			return err
		}
		updated, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs
			SET state=$2, state_reason=$3, verdict=$4, report=$5, summary_markdown=$6,
			    started_at=coalesce(started_at, $7), finished_at=$7, updated_at=$7
			WHERE id=$1
			RETURNING `+runSelectCols,
			run.ID, finalState, reason, verdict, nullableJSON(cleanJSON), summary, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		if run.PRNumber > 0 && parsedReport != nil {
			if err := s.enqueuePRReview(ctx, tx, run.ID); err != nil {
				return err
			}
		}
		if run.PRNumber > 0 {
			if err := s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, finalState == StateSucceeded); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !replayed {
		s.hub.KickOutbox()
	}
	return &SubmitResult{Run: updated, Replayed: replayed}, nil
}

func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}
