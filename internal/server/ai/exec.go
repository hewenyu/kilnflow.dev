package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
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

func (s *Service) AcquireNext(ctx context.Context, req AcquireRequest) (*AcquireResult, error) {
	now := s.now()
	if req.IdempotencyKey != "" {
		res, found, err := s.replayAcquire(ctx, req.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if found {
			return res, nil
		}
	}
	var out *AcquireResult
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs r
			WHERE r.state = $1
			  AND ($2 = '' OR lower(r.repo_name) = lower($2))
			  AND ($3 = '' OR r.provider = $3)
			  AND (SELECT count(*) FROM ai_review_runs r2 WHERE r2.repo_id = r.repo_id AND r2.state = $4) < r.max_concurrency
			ORDER BY r.ready_at ASC NULLS FIRST, r.id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1`,
			StateReady, strings.TrimSpace(req.RepoFilter), strings.TrimSpace(req.Provider), StateRunning))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		run.Epoch++
		run.AttemptCount++
		run.State = StateRunning
		brief := renderTaskBrief(run)
		bindDL := now.Add(time.Duration(run.BindTimeoutSeconds) * time.Second)
		execDL := now.Add(time.Duration(run.TimeoutSeconds) * time.Second)
		var att Attempt
		err = tx.QueryRow(ctx, `INSERT INTO ai_review_attempts (
			run_id, number, epoch, idempotency_key, environment_id,
			task_brief, phase, bind_deadline, execution_deadline, started_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING id, run_id, number, epoch, idempotency_key, environment_id,
			session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
			outcome_reason, verdict, report, raw_output, started_at, finished_at`,
			run.ID, run.AttemptCount, run.Epoch, req.IdempotencyKey, req.EnvironmentID,
			brief, PhaseStarting, bindDL, execDL, now,
		).Scan(&att.ID, &att.RunID, &att.Number, &att.Epoch, &att.IdempotencyKey, &att.EnvironmentID,
			&att.SessionID, &att.SessionURL, &att.TaskBrief, &att.Phase, &att.BindDeadline, &att.BoundAt, &att.ExecutionDeadline,
			&att.OutcomeReason, &att.Verdict, &att.ReportJSON, &att.RawOutput, &att.StartedAt, &att.FinishedAt)
		if err != nil {
			return err
		}
		run, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs
			SET state=$2, epoch=$3, attempt_count=$4, current_attempt_id=$5,
			    started_at=coalesce(started_at, $6), updated_at=$6
			WHERE id=$1
			RETURNING `+runSelectCols,
			run.ID, StateRunning, run.Epoch, run.AttemptCount, att.ID, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		out = &AcquireResult{
			Action:            "start_new",
			Run:               run,
			Attempt:           &att,
			TaskBrief:         brief,
			BindDeadline:      bindDL,
			ExecutionDeadline: execDL,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return &AcquireResult{Action: "idle"}, nil
	}
	s.hub.All()
	return out, nil
}

func (s *Service) replayAcquire(ctx context.Context, idemKey string) (*AcquireResult, bool, error) {
	var att Attempt
	err := s.db.QueryRow(ctx, `SELECT id, run_id, number, epoch, idempotency_key, environment_id,
		session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
		outcome_reason, verdict, report, raw_output, started_at, finished_at
		FROM ai_review_attempts WHERE idempotency_key=$1 ORDER BY id DESC LIMIT 1`, idemKey).
		Scan(&att.ID, &att.RunID, &att.Number, &att.Epoch, &att.IdempotencyKey, &att.EnvironmentID,
			&att.SessionID, &att.SessionURL, &att.TaskBrief, &att.Phase, &att.BindDeadline, &att.BoundAt, &att.ExecutionDeadline,
			&att.OutcomeReason, &att.Verdict, &att.ReportJSON, &att.RawOutput, &att.StartedAt, &att.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	run, err := s.GetRun(ctx, att.RunID)
	if err != nil {
		return nil, false, err
	}
	if run.State != StateRunning || run.Epoch != att.Epoch {
		return nil, false, nil
	}
	return &AcquireResult{
		Action:            "resume",
		Run:               run,
		Attempt:           &att,
		TaskBrief:         att.TaskBrief,
		BindDeadline:      att.BindDeadline,
		ExecutionDeadline: att.ExecutionDeadline,
	}, true, nil
}

func (s *Service) BindSession(ctx context.Context, req BindRequest) (*Attempt, error) {
	if req.RunID <= 0 || req.Epoch <= 0 || strings.TrimSpace(req.SessionID) == "" {
		return nil, ErrInvalidArg
	}
	now := s.now()
	var att Attempt
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, req.RunID))
		if err != nil {
			return err
		}
		if run.Epoch != req.Epoch || run.State != StateRunning {
			return ErrStaleEpoch
		}
		return tx.QueryRow(ctx, `UPDATE ai_review_attempts
			SET session_id=$3,
			    session_url=CASE WHEN $4<>'' THEN $4 ELSE session_url END,
			    environment_id=CASE WHEN $5<>'' THEN $5 ELSE environment_id END,
			    bound_at=coalesce(bound_at, $6),
			    phase=$7
			WHERE run_id=$1 AND epoch=$2
			RETURNING id, run_id, number, epoch, idempotency_key, environment_id,
				session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
				outcome_reason, verdict, report, raw_output, started_at, finished_at`,
			req.RunID, req.Epoch, strings.TrimSpace(req.SessionID), strings.TrimSpace(req.SessionURL),
			strings.TrimSpace(req.EnvironmentID), now, PhaseRunning,
		).Scan(&att.ID, &att.RunID, &att.Number, &att.Epoch, &att.IdempotencyKey, &att.EnvironmentID,
			&att.SessionID, &att.SessionURL, &att.TaskBrief, &att.Phase, &att.BindDeadline, &att.BoundAt, &att.ExecutionDeadline,
			&att.OutcomeReason, &att.Verdict, &att.ReportJSON, &att.RawOutput, &att.StartedAt, &att.FinishedAt)
	})
	if err != nil {
		return nil, err
	}
	return &att, nil
}

func (s *Service) GetStatus(ctx context.Context, runID, epoch int64) (*StatusResult, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	phase := ""
	if run.CurrentAttemptID != nil {
		_ = s.db.QueryRow(ctx, `SELECT phase FROM ai_review_attempts WHERE id=$1`, *run.CurrentAttemptID).Scan(&phase)
	}
	return &StatusResult{
		RunID:       run.ID,
		Epoch:       run.Epoch,
		State:       run.State,
		Phase:       phase,
		Cancelled:   run.State == StateCancelled || (epoch > 0 && run.Epoch != epoch),
		StateReason: run.StateReason,
	}, nil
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
		parsedReport = rep
		cleanJSON, err = json.Marshal(rep)
		if err != nil {
			return nil, err
		}
		verdict = rep.Verdict
		if rep.Verdict == aireport.VerdictNoIssues {
			finalState = StateSucceeded
			attPhase = PhaseSucceeded
		} else {
			finalState = StateFailed
			attPhase = PhaseFailed
			reason = rep.Summary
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
		if run.State != StateRunning {
			if isTerminalState(run.State) && run.State == finalState &&
				((len(cleanJSON) == 0 && len(run.ReportJSON) == 0) || bytes.Equal(cleanJSON, run.ReportJSON)) {
				updated = run
				replayed = true
				return nil
			}
			return ErrStaleEpoch
		}
		summary := ""
		if parsedReport != nil {
			summary, _ = renderReviewBody(run, parsedReport)
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts
			SET phase=$3, outcome_reason=$4, verdict=$5, report=$6, raw_output=$7, finished_at=$8
			WHERE run_id=$1 AND epoch=$2`,
			run.ID, req.Epoch, attPhase, reason, verdict, nullableJSON(cleanJSON), req.RawOutput, now); err != nil {
			return err
		}
		updated, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs
			SET state=$2, state_reason=$3, verdict=$4, report=$5, summary_markdown=$6,
			    finished_at=$7, updated_at=$7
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
		s.hub.All()
	}
	return &SubmitResult{Run: updated, Replayed: replayed}, nil
}

func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}
