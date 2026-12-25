package cloudreview

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/mcp"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type Principal struct {
	ID           int64
	Subject      string
	Name         string
	Scopes       []string
	AllowedRepos []string
	Environments map[string]EnvBinding
}

type EnvBinding struct {
	EnvironmentID string `json:"environment_id"`
	Workdir       string `json:"workdir"`
}

func (p *Principal) AllowsRepo(repo string) bool {
	return allowsRepoList(p.AllowedRepos, strings.ToLower(repo))
}

func allowsRepoList(allowed []string, repo string) bool {
	repo = strings.ToLower(repo)
	for _, item := range allowed {
		a := strings.ToLower(strings.TrimSpace(item))
		if a == "*" || a == repo {
			return true
		}
	}
	return false
}

type principalCtxKey struct{}

func withPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

func principalFromContext(ctx context.Context) (*Principal, error) {
	p, ok := ctx.Value(principalCtxKey{}).(*Principal)
	if !ok || p == nil {
		return nil, errors.New("unauthenticated principal")
	}
	return p, nil
}

func (s *Service) RegisterMCP(srv *mcp.Server) {
	srv.RegisterResource(mcp.ResourceDef{
		URI:         HandbookURI,
		Name:        "Kiln Cloud Review Handbook",
		Description: "Versioned first-wake instructions for read-only Codex Cloud review dispatch.",
		MimeType:    "text/markdown",
		Read: func(context.Context) (string, error) {
			return HandbookText(), nil
		},
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "acquire_review",
		Title:       "Acquire Review",
		Description: "Atomically claim the next ready review task or reconcile an existing wake/continuation reference. Only launch a new Cloud session when action is start_new.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"acquire_ref"},
			"properties": map[string]any{
				"acquire_ref": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
			},
		},
		Handler: s.handleAcquireReview,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "sync_review_session",
		Title:       "Sync Review Session",
		Description: "Idempotently bind a Codex Cloud session ID, report launch policy evidence and progress (without extending hard deadlines), or coordinate post-terminal archiving.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"attempt_id", "epoch", "correlation_id"},
			"properties": map[string]any{
				"attempt_id":         map[string]any{"type": "integer", "minimum": 1},
				"epoch":              map[string]any{"type": "integer", "minimum": 1},
				"correlation_id":     map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"session_id":         map[string]any{"type": "string", "maxLength": 200},
				"session_url":        map[string]any{"type": "string", "maxLength": 1000},
				"declared_selection": map[string]any{"type": "object"},
				"evidence":           map[string]any{"type": "array"},
				"progress":           map[string]any{"type": "object"},
				"lifecycle":          map[string]any{"type": "string", "enum": []any{"binding", "running", "archive_requested", "archived", "archive_failed"}},
				"archive_error":      map[string]any{"type": "string", "maxLength": 1000},
			},
		},
		Handler: s.handleSyncSession,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "submit_review",
		Title:       "Submit Review",
		Description: "Submit exactly one of compact_report (<= 16 KiB UTF-8 JSON), upload_receipt, or structured failure for an attempt. Returns result_ack when persisted.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"attempt_id", "epoch", "scope_ref", "policy_ref"},
			"properties": map[string]any{
				"attempt_id":        map[string]any{"type": "integer", "minimum": 1},
				"epoch":             map[string]any{"type": "integer", "minimum": 1},
				"scope_ref":         map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"policy_ref":        map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"session_id":        map[string]any{"type": "string", "maxLength": 200},
				"repo_id":           map[string]any{"type": "integer"},
				"environment_id":    map[string]any{"type": "string", "maxLength": 200},
				"reviewed_head_sha": map[string]any{"type": "string", "maxLength": 64},
				"reviewed_base_sha": map[string]any{"type": "string", "maxLength": 64},
				"completed_at":      map[string]any{"type": "string", "maxLength": 64},
				"verdict":           map[string]any{"type": "string", "enum": []any{"no_issues", "issues_found", "incomplete"}},
				"compact_report":    map[string]any{"type": "string"},
				"upload_receipt":    map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"failure":           map[string]any{"type": "object"},
			},
		},
		Handler: s.handleSubmitReview,
	})
	srv.RegisterTool(mcp.ToolDef{
		Name:        "get_review_status",
		Title:       "Get Review Status",
		Description: "Read-only reconciliation for an acquire_ref or attempt binding. Use after timeouts, cancellations, or lost replies.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"acquire_ref": map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
				"attempt_id":  map[string]any{"type": "integer", "minimum": 1},
				"epoch":       map[string]any{"type": "integer", "minimum": 1},
				"session_id":  map[string]any{"type": "string", "maxLength": 200},
			},
		},
		Handler: s.handleGetStatus,
	})
}

func jsonToolResult(v any, isErr bool) *mcp.ToolResult {
	b := mustJSON(v)
	return &mcp.ToolResult{
		Content:           []mcp.ContentItem{{Type: "text", Text: string(b)}},
		StructuredContent: v,
		IsError:           isErr,
	}
}

func (s *Service) handleAcquireReview(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	p, err := principalFromContext(ctx)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	if !slices.Contains(p.Scopes, ScopeReview) {
		return nil, mcp.NewRPCError(mcp.CodeForbidden, "principal lacks "+ScopeReview+" scope", nil)
	}
	var args struct {
		AcquireRef string `json:"acquire_ref"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid acquire_review arguments", nil)
	}
	now := s.now()
	var resp map[string]any
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var pState string
		if err := tx.QueryRow(ctx, `SELECT state FROM ai_mcp_principals WHERE id=$1 FOR UPDATE`, p.ID).Scan(&pState); err != nil {
			return err
		}
		if pState != "active" {
			return mcp.NewRPCError(mcp.CodeUnauthorized, "principal revoked", nil)
		}
		var mappedAttempt int64
		err := tx.QueryRow(ctx, `SELECT attempt_id FROM ai_cloud_acquire_refs WHERE principal_id=$1 AND acquire_ref=$2`,
			p.ID, args.AcquireRef).Scan(&mappedAttempt)
		if err == nil {
			resp, err = s.reconcileAttemptTx(ctx, tx, p.ID, mappedAttempt, "", now)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		resp, err = s.claimNextTaskTx(ctx, tx, p, args.AcquireRef, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func (s *Service) claimNextTaskTx(ctx context.Context, tx pgx.Tx, p *Principal, acquireRef string, now time.Time) (map[string]any, error) {
	rows, err := tx.Query(ctx, `SELECT id, repo_id, repo_name, mode, pr_number, head_ref, head_sha, base_ref, base_sha,
			max_concurrency, bind_timeout_seconds, timeout_seconds, result_grace_seconds,
			risk_tier, requested_policy, scope_ref, policy_ref, rules_commit, rules_digest,
			instructions, allowed_repos, prior_findings, ci_snapshot, ready_gen, epoch
		FROM ai_cloud_tasks
		WHERE state='ready'
		ORDER BY priority DESC, ready_at, id
		LIMIT 50 FOR UPDATE SKIP LOCKED`)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id, repoID, epoch                int64
		repoName, mode, headRef, headSHA string
		baseRef, baseSHA, risk, scopeRef string
		policyRef, rulesCommit           string
		rulesDigest, instructions        string
		prNum, maxConc, bindSec, timeSec int
		graceSec, readyGen               int
		policyRaw, priorRaw, ciRaw       []byte
		allowedRepos                     []string
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		err := r.Scan(&c.id, &c.repoID, &c.repoName, &c.mode, &c.prNum, &c.headRef, &c.headSHA, &c.baseRef, &c.baseSHA,
			&c.maxConc, &c.bindSec, &c.timeSec, &c.graceSec,
			&c.risk, &c.policyRaw, &c.scopeRef, &c.policyRef, &c.rulesCommit, &c.rulesDigest,
			&c.instructions, &c.allowedRepos, &c.priorRaw, &c.ciRaw, &c.readyGen, &c.epoch)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		if !p.AllowsRepo(c.repoName) {
			_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET last_skip_reason='principal_repo_unauthorized' WHERE id=$1`, c.id)
			continue
		}
		env, ok := p.Environments[strings.ToLower(c.repoName)]
		if !ok || env.EnvironmentID == "" {
			env, ok = p.Environments["*"]
		}
		if !ok || env.EnvironmentID == "" {
			_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET last_skip_reason='missing_environment_binding' WHERE id=$1`, c.id)
			continue
		}
		if err := store.LockXact(ctx, tx, fmt.Sprintf("kiln:ai-cloud-quota:%d", c.repoID)); err != nil {
			return nil, err
		}
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND state='running'`, c.repoID).Scan(&running); err != nil {
			return nil, err
		}
		if running >= c.maxConc {
			_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET last_skip_reason=$2 WHERE id=$1`,
				c.id, fmt.Sprintf("repo_concurrency_limit:%d", c.maxConc))
			continue
		}
		var pol Policy
		if err := json.Unmarshal(c.policyRaw, &pol); err != nil {
			return nil, err
		}
		if err := ValidatePolicyCombination(s.models, pol); err != nil {
			_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='blocked', state_reason=$2, updated_at=$3 WHERE id=$1`,
				c.id, err.Error(), now)
			continue
		}
		nextEpoch := c.epoch + 1
		idempotencyKey := fmt.Sprintf("acq:%s:%d:%d", p.Subject, c.id, c.readyGen)
		corrID := "corr_" + randtoken.New(16)
		bindDeadline := now.Add(time.Duration(c.bindSec) * time.Second)
		uploadTarget := ""
		var uploadSlot, uploadToken string
		if s.cfg.EnableDirectUpload {
			uploadSlot = "upl_" + randtoken.New(12)
			uploadToken = randtoken.New(24)
			uploadTarget = fmt.Sprintf("%s/mcp/uploads/%s?token=%s", strings.TrimRight(s.cfg.PublicURL, "/"), uploadSlot, uploadToken)
		}
		brief, err := RenderTaskBrief(BriefInput{
			TaskID:         c.id,
			AttemptID:      0,
			Epoch:          nextEpoch,
			CorrelationID:  corrID,
			RepoID:         c.repoID,
			RepoName:       c.repoName,
			EnvironmentID:  env.EnvironmentID,
			Workdir:        env.Workdir,
			Mode:           c.mode,
			PRNumber:       c.prNum,
			HeadRef:        c.headRef,
			HeadSHA:        c.headSHA,
			BaseRef:        c.baseRef,
			BaseSHA:        c.baseSHA,
			ScopeRef:       c.scopeRef,
			PolicyRef:      c.policyRef,
			Policy:         pol,
			RulesCommit:    c.rulesCommit,
			RulesDigest:    c.rulesDigest,
			Instructions:   c.instructions,
			AllowedRepos:   c.allowedRepos,
			PriorFindings:  c.priorRaw,
			CISnapshot:     c.ciRaw,
			Deadline:       now.Add(time.Duration(c.timeSec) * time.Second),
			UploadTarget:   uploadTarget,
			UploadMaxBytes: s.cfg.UploadMaxBytes,
		})
		if err != nil {
			_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='blocked', state_reason=$2, updated_at=$3 WHERE id=$1`,
				c.id, "brief_incomplete:"+err.Error(), now)
			continue
		}
		snap := PolicySnapshot{RiskTier: c.risk, Requested: pol}
		var attemptID int64
		if err := tx.QueryRow(ctx, `INSERT INTO ai_cloud_attempts (
				task_id, epoch, ready_gen, principal_id, idempotency_key, correlation_id,
				environment_id, workdir, scope_ref, policy_ref, policy_snapshot,
				task_brief, task_brief_digest, phase, launch_granted, bind_deadline, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'starting',true,$14,$15)
			RETURNING id`,
			c.id, nextEpoch, c.readyGen, p.ID, idempotencyKey, corrID,
			env.EnvironmentID, env.Workdir, c.scopeRef, c.policyRef, mustJSON(snap),
			ScrubUploadTokens(brief), sha256Hex([]byte(ScrubUploadTokens(brief))), bindDeadline, now,
		).Scan(&attemptID); err != nil {
			return nil, err
		}
		brief, _ = RenderTaskBrief(BriefInput{
			TaskID:         c.id,
			AttemptID:      attemptID,
			Epoch:          nextEpoch,
			CorrelationID:  corrID,
			RepoID:         c.repoID,
			RepoName:       c.repoName,
			EnvironmentID:  env.EnvironmentID,
			Workdir:        env.Workdir,
			Mode:           c.mode,
			PRNumber:       c.prNum,
			HeadRef:        c.headRef,
			HeadSHA:        c.headSHA,
			BaseRef:        c.baseRef,
			BaseSHA:        c.baseSHA,
			ScopeRef:       c.scopeRef,
			PolicyRef:      c.policyRef,
			Policy:         pol,
			RulesCommit:    c.rulesCommit,
			RulesDigest:    c.rulesDigest,
			Instructions:   c.instructions,
			AllowedRepos:   c.allowedRepos,
			PriorFindings:  c.priorRaw,
			CISnapshot:     c.ciRaw,
			Deadline:       now.Add(time.Duration(c.timeSec) * time.Second),
			UploadTarget:   uploadTarget,
			UploadMaxBytes: s.cfg.UploadMaxBytes,
		})
		sanitizedBrief := ScrubUploadTokens(brief)
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET task_brief=$2, task_brief_digest=$3 WHERE id=$1`,
			attemptID, sanitizedBrief, sha256Hex([]byte(sanitizedBrief))); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
			SET state='running', state_reason='acquired', last_skip_reason='', epoch=$2,
			    attempt_count=attempt_count+1, current_attempt_id=$3, started_at=coalesce(started_at, $4), updated_at=$4
			WHERE id=$1`, c.id, nextEpoch, attemptID, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ai_cloud_acquire_refs (principal_id, acquire_ref, attempt_id, created_at)
			VALUES ($1,$2,$3,$4)`, p.ID, acquireRef, attemptID, now); err != nil {
			return nil, err
		}
		resp := map[string]any{
			"action":            ActionStartNew,
			"task_id":           c.id,
			"attempt_id":        attemptID,
			"epoch":             nextEpoch,
			"correlation_id":    corrID,
			"idempotency_key":   idempotencyKey,
			"bind_deadline":     bindDeadline.UTC().Format(time.RFC3339),
			"scope_ref":         c.scopeRef,
			"policy_ref":        c.policyRef,
			"policy_snapshot":   snap,
			"repo_id":           c.repoID,
			"repository":        c.repoName,
			"environment_id":    env.EnvironmentID,
			"mode":              c.mode,
			"codex_task_brief":  brief,
			"task_brief_digest": sha256Hex([]byte(sanitizedBrief)),
		}
		if uploadSlot != "" {
			exp := now.Add(s.cfg.UploadTTL)
			if _, err := tx.Exec(ctx, `INSERT INTO ai_cloud_uploads (
					slot_id, attempt_id, epoch, principal_id, token_hash, expires_at, max_bytes, max_puts, created_at
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
				uploadSlot, attemptID, nextEpoch, p.ID, sha256Bytes([]byte(uploadToken)), exp,
				s.cfg.UploadMaxBytes, s.cfg.UploadMaxPuts, now); err != nil {
				return nil, err
			}
			resp["upload_target"] = map[string]any{
				"method":     http.MethodPut,
				"url":        uploadTarget,
				"expires_at": exp.UTC().Format(time.RFC3339),
				"max_bytes":  s.cfg.UploadMaxBytes,
				"max_puts":   s.cfg.UploadMaxPuts,
			}
		}
		return resp, nil
	}
	return map[string]any{"action": ActionIdle}, nil
}

type syncSessionArgs struct {
	AttemptID         int64            `json:"attempt_id"`
	Epoch             int64            `json:"epoch"`
	CorrelationID     string           `json:"correlation_id"`
	SessionID         string           `json:"session_id"`
	SessionURL        string           `json:"session_url"`
	DeclaredSelection *Policy          `json:"declared_selection"`
	Evidence          []PolicyEvidence `json:"evidence"`
	Progress          map[string]any   `json:"progress"`
	Lifecycle         string           `json:"lifecycle"`
	ArchiveError      string           `json:"archive_error"`
}

func (s *Service) handleSyncSession(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	p, err := principalFromContext(ctx)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	var args syncSessionArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid sync_review_session arguments", nil)
	}
	now := s.now()
	var resp map[string]any
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var (
			taskID, ownerID, attEpoch   int64
			corrID, phase               string
			boundSession                *string
			bindDeadline                time.Time
			execDeadline, graceDeadline *time.Time
			polSnapRaw                  []byte
			timeoutSec, graceSec        int
			taskState                   string
			cancelReq                   bool
			repoName                    string
		)
		err := tx.QueryRow(ctx, `SELECT a.task_id, a.principal_id, a.epoch, a.correlation_id, a.phase,
				a.session_id, a.bind_deadline, a.execution_deadline, a.grace_deadline, a.policy_snapshot,
				t.timeout_seconds, t.result_grace_seconds, t.state, t.cancel_requested, t.repo_name
			FROM ai_cloud_attempts a
			JOIN ai_cloud_tasks t ON t.id=a.task_id
			WHERE a.id=$1 FOR UPDATE`, args.AttemptID).
			Scan(&taskID, &ownerID, &attEpoch, &corrID, &phase,
				&boundSession, &bindDeadline, &execDeadline, &graceDeadline, &polSnapRaw,
				&timeoutSec, &graceSec, &taskState, &cancelReq, &repoName)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (ownerID != p.ID || attEpoch != args.Epoch || corrID != args.CorrelationID)) {
			return mcp.NewRPCError(mcp.CodeConflict, "stale or mismatched attempt binding", map[string]any{"code": "stale_epoch"})
		}
		if err != nil {
			return err
		}
		if args.Lifecycle == "archive_requested" || args.Lifecycle == "archived" || args.Lifecycle == "archive_failed" {
			resp, err = s.handleArchiveSyncTx(ctx, tx, args.AttemptID, phase, boundSession, args.SessionID, args.Lifecycle, args.ArchiveError, now)
			return err
		}
		if cancelReq || phase == PhaseCancelled || phase == PhaseTimedOut || phase == PhaseSucceeded || phase == PhaseFailed {
			resp = map[string]any{
				"action":     ActionStop,
				"attempt_id": args.AttemptID,
				"epoch":      attEpoch,
				"phase":      phase,
				"task_state": taskState,
			}
			return nil
		}
		if args.SessionID == "" {
			return mcp.NewRPCError(mcp.CodeInvalidParams, "session_id is required when binding or updating session", nil)
		}
		if boundSession != nil && *boundSession != args.SessionID {
			return mcp.NewRPCError(mcp.CodeConflict, "attempt is already bound to a different session_id", map[string]any{"code": "session_mismatch"})
		}
		if phase == PhaseStarting {
			resp, err = s.bindSessionTx(ctx, tx, args, taskID, attEpoch, repoName, bindDeadline, polSnapRaw, timeoutSec, graceSec, now)
			return err
		}
		resp, err = s.updateProgressTx(ctx, tx, args.AttemptID, attEpoch, *boundSession, execDeadline, graceDeadline, args.Progress, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func (s *Service) bindSessionTx(
	ctx context.Context, tx pgx.Tx, args syncSessionArgs,
	taskID, attEpoch int64, repoName string, bindDeadline time.Time, polSnapRaw []byte,
	timeoutSec, graceSec int, now time.Time,
) (map[string]any, error) {
	if now.After(bindDeadline) {
		return map[string]any{"action": ActionStop, "attempt_id": args.AttemptID, "reason": "bind_deadline_expired"}, nil
	}
	var snap PolicySnapshot
	if err := json.Unmarshal(polSnapRaw, &snap); err != nil {
		return nil, err
	}
	ok, unverified, blockReason := VerifySessionPolicy(snap.Requested, args.DeclaredSelection, args.Evidence)
	snap.Declared = args.DeclaredSelection
	snap.Evidence = args.Evidence
	snap.UnverifiedFields = unverified
	snap.Verified = ok && len(unverified) == 0
	snap.BlockReason = blockReason
	if !ok {
		return s.blockPolicyTx(ctx, tx, taskID, args.AttemptID, attEpoch, repoName, args.SessionID, snap, blockReason, now)
	}
	execDL := now.Add(time.Duration(timeoutSec) * time.Second)
	graceDL := execDL.Add(time.Duration(graceSec) * time.Second)
	prog := []byte("{}")
	if len(args.Progress) > 0 {
		prog = mustJSON(args.Progress)
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='running', session_id=$2, session_url=$3, bound_at=$4,
		    execution_deadline=$5, grace_deadline=$6, policy_snapshot=$7, progress=$8
		WHERE id=$1`,
		args.AttemptID, args.SessionID, args.SessionURL, now, execDL, graceDL, mustJSON(snap), prog); err != nil {
		if strings.Contains(err.Error(), "ai_cloud_attempts_session") {
			return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
		}
		return nil, err
	}
	return map[string]any{
		"action":             ActionResumeSession,
		"attempt_id":         args.AttemptID,
		"epoch":              attEpoch,
		"session_id":         args.SessionID,
		"execution_deadline": execDL.UTC().Format(time.RFC3339),
		"grace_deadline":     graceDL.UTC().Format(time.RFC3339),
		"policy_snapshot":    snap,
	}, nil
}

func (s *Service) blockPolicyTx(
	ctx context.Context, tx pgx.Tx, taskID, attemptID, attEpoch int64,
	repoName, sessionID string, snap PolicySnapshot, blockReason string, now time.Time,
) (map[string]any, error) {
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='failed', launch_granted=false, policy_snapshot=$2,
		    failure_stage='policy_verification', failure_code='policy_blocked',
		    failure_message=$3, finished_at=$4
		WHERE id=$1`, attemptID, mustJSON(snap), blockReason, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state='failed', state_reason=$2, finished_at=$3, updated_at=$3
		WHERE id=$1`, taskID, blockReason, now); err != nil {
		return nil, err
	}
	if err := s.enqueueCancelledTx(ctx, tx, repoName, attemptID, attEpoch, sessionID, "policy_blocked", now); err != nil {
		return nil, err
	}
	return map[string]any{
		"action":          ActionStop,
		"attempt_id":      attemptID,
		"epoch":           attEpoch,
		"policy_snapshot": snap,
		"reason":          blockReason,
	}, nil
}

func (s *Service) updateProgressTx(
	ctx context.Context, tx pgx.Tx, attemptID, attEpoch int64,
	sessionID string, execDeadline, graceDeadline *time.Time, progress map[string]any, now time.Time,
) (map[string]any, error) {
	resp := map[string]any{
		"action":             ActionResumeSession,
		"attempt_id":         attemptID,
		"epoch":              attEpoch,
		"session_id":         sessionID,
		"execution_deadline": execDeadline.UTC().Format(time.RFC3339),
		"grace_deadline":     graceDeadline.UTC().Format(time.RFC3339),
	}
	if execDeadline != nil && now.After(*execDeadline) {
		resp["notice"] = "execution_deadline_reached_only_final_result_accepted"
		return resp, nil
	}
	if len(progress) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET progress=$2 WHERE id=$1`, attemptID, mustJSON(progress)); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (s *Service) handleArchiveSyncTx(ctx context.Context, tx pgx.Tx, attemptID int64, phase string, boundSession *string, reqSession, lifecycle, archiveErr string, now time.Time) (map[string]any, error) {
	if phase != PhaseSucceeded && phase != PhaseFailed && phase != PhaseTimedOut && phase != PhaseCancelled {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "cannot archive non-terminal attempt", map[string]any{"code": "attempt_not_terminal"})
	}
	if boundSession == nil || *boundSession == "" {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "cannot archive attempt without persisted session_id", map[string]any{"code": "missing_session"})
	}
	if reqSession != "" && reqSession != *boundSession {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id mismatch on archive", map[string]any{"code": "session_mismatch"})
	}
	switch lifecycle {
	case "archive_requested":
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
			SET archive_state=CASE WHEN archive_state='archived' THEN 'archived' ELSE 'confirmed' END,
			    archive_confirmed_at=coalesce(archive_confirmed_at, $2)
			WHERE id=$1`, attemptID, now); err != nil {
			return nil, err
		}
		return map[string]any{
			"action":        ActionArchiveSession,
			"archive_ack":   true,
			"archive_state": ArchiveConfirmed,
			"attempt_id":    attemptID,
			"session_id":    *boundSession,
		}, nil
	case "archived":
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
			SET archive_state='archived', archived_at=$2, archive_attempts=archive_attempts+1, archive_error=''
			WHERE id=$1`, attemptID, now); err != nil {
			return nil, err
		}
		return map[string]any{
			"action":        ActionStop,
			"archive_ack":   true,
			"archive_state": ArchiveArchived,
			"attempt_id":    attemptID,
			"session_id":    *boundSession,
		}, nil
	default:
		cleanErr := ScrubUploadTokens(mcp.ScrubSecretText(archiveErr))
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
			SET archive_state='failed', archive_attempts=archive_attempts+1, archive_error=$2
			WHERE id=$1`, attemptID, cleanErr); err != nil {
			return nil, err
		}
		return map[string]any{
			"action":        ActionArchiveSession,
			"archive_ack":   false,
			"archive_state": ArchiveFailed,
			"attempt_id":    attemptID,
			"session_id":    *boundSession,
			"archive_error": cleanErr,
		}, nil
	}
}

type failurePayload struct {
	Stage             string   `json:"stage"`
	ReasonCode        string   `json:"reason_code"`
	Message           string   `json:"message"`
	MissingConditions []string `json:"missing_conditions"`
}

type submitReviewArgs struct {
	AttemptID       int64           `json:"attempt_id"`
	Epoch           int64           `json:"epoch"`
	ScopeRef        string          `json:"scope_ref"`
	PolicyRef       string          `json:"policy_ref"`
	SessionID       string          `json:"session_id"`
	RepoID          int64           `json:"repo_id"`
	EnvironmentID   string          `json:"environment_id"`
	ReviewedHeadSHA string          `json:"reviewed_head_sha"`
	ReviewedBaseSHA string          `json:"reviewed_base_sha"`
	CompletedAt     string          `json:"completed_at"`
	Verdict         string          `json:"verdict"`
	CompactReport   *string         `json:"compact_report"`
	UploadReceipt   string          `json:"upload_receipt"`
	Failure         *failurePayload `json:"failure"`
}

type submitAttemptRow struct {
	taskID, ownerID, attEpoch, repoID int64
	repoName, mode, envID             string
	scopeRef, policyRef, phase        string
	headSHA, baseSHA                  string
	boundSession                      *string
	execDeadline, graceDeadline       *time.Time
	finalKey, subDigest               *string
	resultAckRaw                      []byte
	cancelReq                         bool
}

type submitOutcome struct {
	subMode      string
	verdict      string
	taskState    string
	attemptPhase string
	rawReport    []byte
	rawHash      string
	parsedJSON   []byte
	failStage    string
	failCode     string
	failMsg      string
	missingConds []string
	stateReason  string
	headSHA      string
	baseSHA      string
	retryableErr *mcp.RPCError
}

func (s *Service) handleSubmitReview(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	p, err := principalFromContext(ctx)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	var args submitReviewArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid submit_review arguments", nil)
	}
	if err := checkExactlyOneSubmitMode(args); err != nil {
		return nil, err
	}
	canonRaw, cerr := mcp.CanonicalJSON(raw)
	if cerr != nil {
		canonRaw = raw
	}
	digest := sha256Hex(canonRaw)
	now := s.now()
	var resp map[string]any

	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		st, err := loadSubmitAttemptTx(ctx, tx, args.AttemptID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (st.ownerID != p.ID || st.attEpoch != args.Epoch)) {
			return mcp.NewRPCError(mcp.CodeConflict, "stale or unauthorized attempt", map[string]any{"code": "stale_epoch"})
		}
		if err != nil {
			return err
		}
		if st.scopeRef != args.ScopeRef || st.policyRef != args.PolicyRef {
			return mcp.NewRPCError(mcp.CodeConflict, "scope_ref or policy_ref mismatch", map[string]any{"code": "ref_mismatch"})
		}
		if st.finalKey != nil {
			resp, err = replayFinalizedAttempt(st, digest)
			return err
		}
		if err := checkSubmitWindow(st, args.CompletedAt, now); err != nil {
			return err
		}
		out, err := s.resolveSubmitOutcomeTx(ctx, tx, p, st, args, now)
		if err != nil {
			return err
		}
		if out.retryableErr != nil {
			return out.retryableErr
		}
		resp, err = s.persistSubmitOutcomeTx(ctx, tx, st, args.AttemptID, digest, out, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func checkExactlyOneSubmitMode(args submitReviewArgs) error {
	modes := 0
	if args.CompactReport != nil {
		modes++
	}
	if args.UploadReceipt != "" {
		modes++
	}
	if args.Failure != nil {
		modes++
	}
	if modes != 1 {
		return mcp.NewRPCError(mcp.CodeInvalidParams, "exactly one of compact_report, upload_receipt, or failure is required", nil)
	}
	return nil
}

func loadSubmitAttemptTx(ctx context.Context, tx pgx.Tx, attemptID int64) (submitAttemptRow, error) {
	var st submitAttemptRow
	err := tx.QueryRow(ctx, `SELECT a.task_id, a.principal_id, a.epoch, a.environment_id, a.scope_ref, a.policy_ref,
			a.phase, a.session_id, a.execution_deadline, a.grace_deadline, a.final_key, a.submission_digest, a.result_ack,
			t.repo_id, t.repo_name, t.mode, t.head_sha, t.base_sha, t.cancel_requested
		FROM ai_cloud_attempts a
		JOIN ai_cloud_tasks t ON t.id=a.task_id
		WHERE a.id=$1 FOR UPDATE`, attemptID).
		Scan(&st.taskID, &st.ownerID, &st.attEpoch, &st.envID, &st.scopeRef, &st.policyRef,
			&st.phase, &st.boundSession, &st.execDeadline, &st.graceDeadline, &st.finalKey, &st.subDigest, &st.resultAckRaw,
			&st.repoID, &st.repoName, &st.mode, &st.headSHA, &st.baseSHA, &st.cancelReq)
	return st, err
}

func replayFinalizedAttempt(st submitAttemptRow, digest string) (map[string]any, error) {
	if st.subDigest != nil && *st.subDigest == digest && len(st.resultAckRaw) > 0 {
		var ack map[string]any
		if err := json.Unmarshal(st.resultAckRaw, &ack); err != nil {
			return nil, err
		}
		ack["replayed"] = true
		return ack, nil
	}
	return nil, mcp.NewRPCError(mcp.CodeConflict, "attempt already finalized with different content", map[string]any{"code": "result_conflict"})
}

func checkSubmitWindow(st submitAttemptRow, completedAtRaw string, now time.Time) error {
	if st.cancelReq || st.phase == PhaseCancelled {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt has been cancelled or superseded", map[string]any{"code": "cancelled"})
	}
	if st.phase == PhaseTimedOut {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt has timed out", map[string]any{"code": "timed_out"})
	}
	if st.graceDeadline != nil && now.After(*st.graceDeadline) {
		return mcp.NewRPCError(mcp.CodeConflict, "result grace deadline expired", map[string]any{"code": "grace_expired"})
	}
	if st.execDeadline != nil && now.After(*st.execDeadline) && st.graceDeadline != nil {
		completedAt, perr := time.Parse(time.RFC3339, completedAtRaw)
		if perr != nil || completedAt.After(*st.execDeadline) {
			return mcp.NewRPCError(mcp.CodeConflict, "grace period only accepts results completed before execution_deadline", map[string]any{"code": "completed_after_deadline"})
		}
	}
	return nil
}

func (s *Service) resolveSubmitOutcomeTx(ctx context.Context, tx pgx.Tx, p *Principal, st submitAttemptRow, args submitReviewArgs, now time.Time) (submitOutcome, error) {
	switch {
	case args.Failure != nil:
		return buildFailureOutcome(st, args)
	case args.CompactReport != nil:
		return buildCompactOutcome(st, args)
	default:
		return s.buildReceiptOutcomeTx(ctx, tx, p, st, args, now)
	}
}

func buildFailureOutcome(st submitAttemptRow, args submitReviewArgs) (submitOutcome, error) {
	if st.boundSession == nil && args.Failure.Stage != PreStartFailed {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeInvalidParams, "unbound attempt may only submit pre_start_failed", map[string]any{"code": "invalid_failure_stage"})
	}
	return submitOutcome{
		subMode:      SubModeFailure,
		failStage:    args.Failure.Stage,
		failCode:     args.Failure.ReasonCode,
		failMsg:      ScrubUploadTokens(mcp.ScrubSecretText(args.Failure.Message)),
		missingConds: nonNilSlice(args.Failure.MissingConditions),
		taskState:    TaskFailed,
		attemptPhase: PhaseFailed,
		stateReason:  args.Failure.Stage + ":" + args.Failure.ReasonCode,
		headSHA:      args.ReviewedHeadSHA,
		baseSHA:      args.ReviewedBaseSHA,
	}, nil
}

func buildCompactOutcome(st submitAttemptRow, args submitReviewArgs) (submitOutcome, error) {
	if st.boundSession == nil || args.SessionID == "" || args.SessionID != *st.boundSession {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "session_id missing or does not match bound session", map[string]any{"code": "session_mismatch"})
	}
	if args.RepoID != 0 && args.RepoID != st.repoID {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "repo_id mismatch", map[string]any{"code": "scope_mismatch"})
	}
	if args.EnvironmentID != "" && args.EnvironmentID != st.envID {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "environment_id mismatch", map[string]any{"code": "env_mismatch"})
	}
	if args.ReviewedHeadSHA != st.headSHA {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "reviewed_head_sha mismatch", map[string]any{"code": "sha_mismatch"})
	}
	if st.mode != ModeManualSnapshot && args.ReviewedBaseSHA != st.baseSHA {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "reviewed_base_sha mismatch", map[string]any{"code": "base_sha_mismatch"})
	}
	raw := []byte(*args.CompactReport)
	if len(raw) > CompactMaxBytes {
		return submitOutcome{
			retryableErr: mcp.NewRPCError(mcp.CodeInvalidParams,
				fmt.Sprintf("compact_report exceeds %d bytes (%d bytes); compress non-essential notes within the same session", CompactMaxBytes, len(raw)),
				map[string]any{"code": "report_too_large", "retryable": true, "max_bytes": CompactMaxBytes}),
		}, nil
	}
	rep, rerr := validateCloudReport(raw, true)
	if rerr != nil {
		return submitOutcome{
			retryableErr: mcp.NewRPCError(mcp.CodeInvalidParams, rerr.Error(),
				map[string]any{"code": "invalid_report", "retryable": true}),
		}, nil
	}
	if args.Verdict != "" && args.Verdict != rep.Verdict {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "declared verdict does not match report verdict", map[string]any{"code": "verdict_mismatch"})
	}
	taskState, attemptPhase, stateReason := verdictTaskOutcome(rep.Verdict)
	return submitOutcome{
		subMode:      SubModeCompact,
		verdict:      rep.Verdict,
		taskState:    taskState,
		attemptPhase: attemptPhase,
		stateReason:  stateReason,
		rawReport:    raw,
		rawHash:      sha256Hex(raw),
		parsedJSON:   rep.Marshal(),
		headSHA:      args.ReviewedHeadSHA,
		baseSHA:      args.ReviewedBaseSHA,
	}, nil
}

func (s *Service) buildReceiptOutcomeTx(ctx context.Context, tx pgx.Tx, p *Principal, st submitAttemptRow, args submitReviewArgs, now time.Time) (submitOutcome, error) {
	if !s.cfg.EnableDirectUpload {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeForbidden, "direct upload path is disabled", map[string]any{"code": "upload_disabled"})
	}
	if st.boundSession == nil || args.SessionID == "" || args.SessionID != *st.boundSession {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "session_id missing or does not match bound session", map[string]any{"code": "session_mismatch"})
	}
	var (
		uAttempt, uEpoch, uOwner int64
		uRaw                     []byte
		uHash                    string
		uConsumed                *time.Time
	)
	err := tx.QueryRow(ctx, `SELECT attempt_id, epoch, principal_id, raw_report, raw_sha256, consumed_at
		FROM ai_cloud_uploads WHERE receipt_id=$1 FOR UPDATE`, args.UploadReceipt).
		Scan(&uAttempt, &uEpoch, &uOwner, &uRaw, &uHash, &uConsumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "upload_receipt not found", map[string]any{"code": "receipt_not_found"})
	}
	if err != nil {
		return submitOutcome{}, err
	}
	if uAttempt != args.AttemptID || uEpoch != st.attEpoch || uOwner != p.ID {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "upload_receipt does not belong to this attempt", map[string]any{"code": "receipt_mismatch"})
	}
	if uConsumed != nil {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "upload_receipt already consumed", map[string]any{"code": "receipt_reused"})
	}
	if args.ReviewedHeadSHA != "" && args.ReviewedHeadSHA != st.headSHA {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "reviewed_head_sha mismatch", map[string]any{"code": "sha_mismatch"})
	}
	if args.ReviewedBaseSHA != "" && st.mode != ModeManualSnapshot && args.ReviewedBaseSHA != st.baseSHA {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "reviewed_base_sha mismatch", map[string]any{"code": "base_sha_mismatch"})
	}
	rep, rerr := validateCloudReport(uRaw, false)
	if rerr != nil {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "uploaded report invalid: "+rerr.Error(), map[string]any{"code": "invalid_report"})
	}
	if args.Verdict != "" && args.Verdict != rep.Verdict {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "declared verdict does not match uploaded report verdict", map[string]any{"code": "verdict_mismatch"})
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_uploads SET consumed_at=$2 WHERE receipt_id=$1`, args.UploadReceipt, now); err != nil {
		return submitOutcome{}, err
	}
	taskState, attemptPhase, stateReason := verdictTaskOutcome(rep.Verdict)
	baseSHA := args.ReviewedBaseSHA
	if st.mode != ModeManualSnapshot {
		baseSHA = cmp.Or(args.ReviewedBaseSHA, st.baseSHA)
	}
	return submitOutcome{
		subMode:      SubModeReceipt,
		verdict:      rep.Verdict,
		taskState:    taskState,
		attemptPhase: attemptPhase,
		stateReason:  stateReason,
		rawReport:    uRaw,
		rawHash:      uHash,
		parsedJSON:   rep.Marshal(),
		headSHA:      cmp.Or(args.ReviewedHeadSHA, st.headSHA),
		baseSHA:      baseSHA,
	}, nil
}

func verdictTaskOutcome(verdict string) (taskState, attemptPhase, stateReason string) {
	if verdict == aireport.VerdictNoIssues {
		return TaskSucceeded, PhaseSucceeded, "no_issues"
	}
	return TaskFailed, PhaseFailed, verdict
}

func (s *Service) persistSubmitOutcomeTx(ctx context.Context, tx pgx.Tx, st submitAttemptRow, attemptID int64, digest string, out submitOutcome, now time.Time) (map[string]any, error) {
	finalID := fmt.Sprintf("attempt:%d:final", attemptID)
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4
		WHERE id=$1`, st.taskID, out.taskState, out.stateReason, now); err != nil {
		return nil, err
	}
	var hasNext bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM ai_cloud_tasks t
		WHERE t.state='ready'
		  AND (SELECT count(*) FROM ai_cloud_tasks r WHERE r.repo_id=t.repo_id AND r.state='running') < t.max_concurrency
	)`).Scan(&hasNext); err != nil {
		return nil, err
	}
	ack := map[string]any{
		"result_ack": map[string]any{
			"final_key":     finalID,
			"attempt_id":    attemptID,
			"epoch":         st.attEpoch,
			"terminal":      true,
			"task_state":    out.taskState,
			"verdict":       out.verdict,
			"report_sha256": out.rawHash,
			"persisted_at":  now.UTC().Format(time.RFC3339),
		},
		"replayed":             false,
		"next_ready_available": hasNext,
	}
	if hasNext {
		ack["continuation_ref"] = "cont_" + randtoken.New(16)
		if err := s.notifyIfNextReadyTx(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase=$2, launch_granted=false, final_key=$3, submission_digest=$4, submission_mode=$5,
		    verdict=$6, failure_stage=$7, failure_code=$8, failure_message=$9, missing_conditions=$10,
		    reviewed_head_sha=$11, reviewed_base_sha=$12, raw_report=$13, raw_report_sha256=$14,
		    parsed_report=$15, result_ack=$16, finished_at=$17
		WHERE id=$1`,
		attemptID, out.attemptPhase, finalID, digest, out.subMode,
		out.verdict, out.failStage, out.failCode, out.failMsg, nonNilSlice(out.missingConds),
		out.headSHA, out.baseSHA, out.rawReport, out.rawHash,
		out.parsedJSON, mustJSON(ack), now); err != nil {
		return nil, err
	}
	return ack, nil
}

func validateCloudReport(raw []byte, checkCompactLines bool) (*aireport.Report, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("report must be valid UTF-8")
	}
	rep, err := aireport.ParseAgent(raw)
	if err != nil {
		return nil, err
	}
	if checkCompactLines {
		for i, c := range rep.CommandsRun {
			if lines := strings.Count(c.Note, "\n") + 1; c.Note != "" && lines > MaxCmdNoteLines {
				return nil, fmt.Errorf("commands_run[%d].note has %d lines (max %d)", i, lines, MaxCmdNoteLines)
			}
		}
	}
	rep = rep.Rewrite(func(s string) string {
		return ScrubUploadTokens(mcp.ScrubSecretText(aireport.ScrubLocalPaths(s)))
	})
	return rep, nil
}

func (s *Service) handleGetStatus(ctx context.Context, raw json.RawMessage) (*mcp.ToolResult, error) {
	p, err := principalFromContext(ctx)
	if err != nil {
		return nil, mcp.NewRPCError(mcp.CodeUnauthorized, err.Error(), nil)
	}
	var args struct {
		AcquireRef string `json:"acquire_ref"`
		AttemptID  int64  `json:"attempt_id"`
		Epoch      int64  `json:"epoch"`
		SessionID  string `json:"session_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid get_review_status arguments", nil)
	}
	if args.AcquireRef == "" && args.AttemptID == 0 {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "acquire_ref or attempt_id is required", nil)
	}
	now := s.now()
	var resp map[string]any
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		attemptID := args.AttemptID
		if attemptID == 0 {
			err := tx.QueryRow(ctx, `SELECT attempt_id FROM ai_cloud_acquire_refs WHERE principal_id=$1 AND acquire_ref=$2`,
				p.ID, args.AcquireRef).Scan(&attemptID)
			if errors.Is(err, pgx.ErrNoRows) {
				resp = map[string]any{"action": ActionIdle}
				return nil
			}
			if err != nil {
				return err
			}
		}
		resp, err = s.reconcileAttemptTx(ctx, tx, p.ID, attemptID, args.SessionID, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func (s *Service) reconcileAttemptTx(ctx context.Context, tx pgx.Tx, principalID, attemptID int64, reqSession string, now time.Time) (map[string]any, error) {
	var (
		taskID, ownerID, epoch int64
		phase, archiveState    string
		sessionID              *string
		bindDL                 time.Time
		execDL, graceDL        *time.Time
		resultAckRaw           []byte
		taskState, taskReason  string
		failCode               string
	)
	err := tx.QueryRow(ctx, `SELECT a.task_id, a.principal_id, a.epoch, a.phase, a.archive_state,
			a.session_id, a.bind_deadline, a.execution_deadline, a.grace_deadline, a.result_ack, a.failure_code,
			t.state, t.state_reason
		FROM ai_cloud_attempts a
		JOIN ai_cloud_tasks t ON t.id=a.task_id
		WHERE a.id=$1`, attemptID).
		Scan(&taskID, &ownerID, &epoch, &phase, &archiveState,
			&sessionID, &bindDL, &execDL, &graceDL, &resultAckRaw, &failCode,
			&taskState, &taskReason)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ownerID != principalID) {
		return nil, mcp.NewRPCError(mcp.CodeForbidden, "attempt not found or not owned by principal", nil)
	}
	if err != nil {
		return nil, err
	}
	sid := ""
	if sessionID != nil {
		sid = *sessionID
	}
	if reqSession != "" && sid != "" && reqSession != sid {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id mismatch", map[string]any{"code": "session_mismatch"})
	}
	action := ActionStop
	switch phase {
	case PhaseStarting:
		if now.After(bindDL) {
			action = ActionStop
		} else {
			action = ActionReconcile
		}
	case PhaseRunning:
		if graceDL != nil && now.After(*graceDL) {
			action = ActionStop
		} else {
			action = ActionResumeSession
		}
	default:
		if sid != "" && archiveState != ArchiveArchived {
			action = ActionArchiveSession
		}
	}
	out := map[string]any{
		"action":        action,
		"task_id":       taskID,
		"attempt_id":    attemptID,
		"epoch":         epoch,
		"phase":         phase,
		"task_state":    taskState,
		"reason":        taskReason,
		"failure_code":  failCode,
		"session_id":    sid,
		"archive_state": archiveState,
		"bind_deadline": bindDL.UTC().Format(time.RFC3339),
	}
	if execDL != nil {
		out["execution_deadline"] = execDL.UTC().Format(time.RFC3339)
	}
	if graceDL != nil {
		out["grace_deadline"] = graceDL.UTC().Format(time.RFC3339)
	}
	if len(resultAckRaw) > 0 {
		var ack map[string]any
		if json.Unmarshal(resultAckRaw, &ack) == nil {
			out["result_ack"] = ack["result_ack"]
		}
	}
	return out, nil
}

var uploadTokenRE = regexp.MustCompile(`(/mcp/uploads/upl_[A-Za-z0-9_-]+\?token=)[A-Za-z0-9_-]+`)

func ScrubUploadTokens(s string) string {
	return uploadTokenRE.ReplaceAllString(s, "${1}<redacted>")
}

func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.EnableDirectUpload {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		http.Error(w, "write-only upload endpoint: only PUT is allowed", http.StatusMethodNotAllowed)
		return
	}
	slot := r.PathValue("slot")
	tok := r.URL.Query().Get("token")
	if slot == "" || tok == "" {
		http.Error(w, "missing upload slot or token", http.StatusUnauthorized)
		return
	}
	now := s.now()
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(s.cfg.UploadMaxBytes)+1))
	if err != nil {
		http.Error(w, "failed to read upload body", http.StatusBadRequest)
		return
	}
	if len(body) > s.cfg.UploadMaxBytes {
		http.Error(w, "upload exceeds configured max bytes", http.StatusRequestEntityTooLarge)
		return
	}
	if !utf8.Valid(body) {
		http.Error(w, "upload must be valid UTF-8", http.StatusBadRequest)
		return
	}
	if _, err := aireport.ParseAgent(body); err != nil {
		http.Error(w, "invalid report JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	hash := sha256Hex(body)
	receiptID := "rcpt_" + randtoken.New(16)
	var status int
	var respErr string

	err = s.db.Tx(r.Context(), func(tx pgx.Tx) error {
		var (
			tokenHash         []byte
			expiresAt         time.Time
			maxBytes, maxPuts int
			putCount          int
			phase             string
			graceDL           *time.Time
			cancelReq         bool
		)
		err := tx.QueryRow(r.Context(), `SELECT u.token_hash, u.expires_at, u.max_bytes, u.max_puts, u.put_count,
				a.phase, a.grace_deadline, t.cancel_requested
			FROM ai_cloud_uploads u
			JOIN ai_cloud_attempts a ON a.id=u.attempt_id
			JOIN ai_cloud_tasks t ON t.id=a.task_id
			WHERE u.slot_id=$1 FOR UPDATE OF u`, slot).
			Scan(&tokenHash, &expiresAt, &maxBytes, &maxPuts, &putCount, &phase, &graceDL, &cancelReq)
		if errors.Is(err, pgx.ErrNoRows) {
			status, respErr = http.StatusNotFound, "upload slot not found"
			return nil
		}
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(sha256Bytes([]byte(tok)), tokenHash) != 1 {
			status, respErr = http.StatusUnauthorized, "invalid upload token"
			return nil
		}
		if now.After(expiresAt) {
			status, respErr = http.StatusGone, "upload slot expired"
			return nil
		}
		if cancelReq || (phase != PhaseStarting && phase != PhaseRunning) || (graceDL != nil && now.After(*graceDL)) {
			status, respErr = http.StatusConflict, "attempt is no longer accepting uploads"
			return nil
		}
		if len(body) > maxBytes {
			status, respErr = http.StatusRequestEntityTooLarge, "upload exceeds slot max_bytes"
			return nil
		}
		if putCount >= maxPuts {
			status, respErr = http.StatusConflict, "upload attempt limit exceeded"
			return nil
		}
		_, err = tx.Exec(r.Context(), `UPDATE ai_cloud_uploads
			SET put_count=put_count+1, receipt_id=$2, raw_report=$3, raw_sha256=$4, uploaded_at=$5
			WHERE slot_id=$1`, slot, receiptID, body, hash, now)
		return err
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if status != 0 {
		http.Error(w, respErr, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"upload_receipt": receiptID,
		"sha256":         hash,
		"bytes":          len(body),
	})
}
