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
	"github.com/hewenyu/kilnflow.dev/internal/release"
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
	repoFilter := strings.TrimSpace(req.RepoFilter)
	provider := strings.TrimSpace(req.Provider)
	var (
		out     *AcquireResult
		kickBox bool
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if req.IdempotencyKey != "" {
			res, found, err := s.replayAcquireTx(ctx, tx, req.IdempotencyKey, provider, repoFilter)
			if err != nil {
				return err
			}
			if found {
				out = res
				return nil
			}
		}
		var candRepoID int64
		err := tx.QueryRow(ctx, `SELECT r.repo_id FROM ai_review_runs r
			WHERE r.state = 'ready'
			  AND ($1 = '' OR lower(r.repo_name) = lower($1))
			  AND ($2 = '' OR r.provider = $2)
			  AND (SELECT count(*) FROM ai_review_runs r2 WHERE r2.repo_id = r.repo_id AND r2.state = 'running') < r.max_concurrency
			ORDER BY r.ready_at ASC NULLS FIRST, r.id ASC
			LIMIT 1`, repoFilter, provider).Scan(&candRepoID)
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
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs r
			WHERE r.state = 'ready'
			  AND r.repo_id = $1
			  AND ($2 = '' OR lower(r.repo_name) = lower($2))
			  AND ($3 = '' OR r.provider = $3)
			  AND (SELECT count(*) FROM ai_review_runs r2 WHERE r2.repo_id = r.repo_id AND r2.state = 'running') < r.max_concurrency
			ORDER BY r.ready_at ASC NULLS FIRST, r.id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1`,
			lockedRepoID, repoFilter, provider))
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
			SET state='running', epoch=$2, attempt_count=$3, current_attempt_id=$4, updated_at=$5
			WHERE id=$1
			RETURNING `+runSelectCols,
			run.ID, run.Epoch, run.AttemptCount, att.ID, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
			return err
		}
		kickBox = true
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
	if kickBox {
		s.hub.KickOutbox()
	}
	return out, nil
}

func (s *Service) replayAcquireTx(ctx context.Context, tx pgx.Tx, idemKey, provider, repoFilter string) (*AcquireResult, bool, error) {
	var att Attempt
	err := tx.QueryRow(ctx, `SELECT id, run_id, number, epoch, idempotency_key, environment_id,
		session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
		outcome_reason, verdict, report, raw_output, started_at, finished_at
		FROM ai_review_attempts WHERE idempotency_key=$1 ORDER BY id DESC LIMIT 1 FOR UPDATE`, idemKey).
		Scan(&att.ID, &att.RunID, &att.Number, &att.Epoch, &att.IdempotencyKey, &att.EnvironmentID,
			&att.SessionID, &att.SessionURL, &att.TaskBrief, &att.Phase, &att.BindDeadline, &att.BoundAt, &att.ExecutionDeadline,
			&att.OutcomeReason, &att.Verdict, &att.ReportJSON, &att.RawOutput, &att.StartedAt, &att.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, att.RunID))
	if err != nil {
		return nil, false, err
	}
	if run.State != StateRunning || run.Epoch != att.Epoch {
		return nil, false, nil
	}
	if provider != "" && run.Provider != provider {
		return nil, false, nil
	}
	if repoFilter != "" && !strings.EqualFold(run.RepoName, repoFilter) {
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
	sessionID := strings.TrimSpace(req.SessionID)
	sessionURL := strings.TrimSpace(req.SessionURL)
	if req.RunID <= 0 || req.Epoch <= 0 || sessionID == "" {
		return nil, ErrInvalidArg
	}
	if sessionURL != "" && !release.SafeWebURL(sessionURL) {
		return nil, fmt.Errorf("%w：session_url 必须是有效的 http/https 地址", ErrInvalidArg)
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
		if err := tx.QueryRow(ctx, `UPDATE ai_review_attempts
			SET session_id=$3,
			    session_url=CASE WHEN $4<>'' THEN $4 ELSE session_url END,
			    environment_id=CASE WHEN $5<>'' THEN $5 ELSE environment_id END,
			    bound_at=coalesce(bound_at, $6),
			    phase=$7
			WHERE run_id=$1 AND epoch=$2
			RETURNING id, run_id, number, epoch, idempotency_key, environment_id,
				session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
				outcome_reason, verdict, report, raw_output, started_at, finished_at`,
			req.RunID, req.Epoch, sessionID, sessionURL,
			strings.TrimSpace(req.EnvironmentID), now, PhaseRunning,
		).Scan(&att.ID, &att.RunID, &att.Number, &att.Epoch, &att.IdempotencyKey, &att.EnvironmentID,
			&att.SessionID, &att.SessionURL, &att.TaskBrief, &att.Phase, &att.BindDeadline, &att.BoundAt, &att.ExecutionDeadline,
			&att.OutcomeReason, &att.Verdict, &att.ReportJSON, &att.RawOutput, &att.StartedAt, &att.FinishedAt); err != nil {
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
		Cancelled:   run.State == StateCancelled || (epoch > 0 && (run.Epoch != epoch || run.State != StateRunning)),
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
