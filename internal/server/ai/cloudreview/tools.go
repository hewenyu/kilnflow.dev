package cloudreview

import (
	"bytes"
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

func (p *Principal) envForRepo(repo string) (EnvBinding, bool) {
	env, ok := p.Environments[strings.ToLower(repo)]
	if !ok || env.EnvironmentID == "" {
		env, ok = p.Environments["*"]
	}
	if !ok || env.EnvironmentID == "" {
		return EnvBinding{}, false
	}
	return env, true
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
				"repo":        map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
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

const claimBatchSize = 50

type acquireScope struct {
	preIssued  bool
	idle       bool
	restricted bool
	allowed    []string
	repoFilter string
	subID      *string
}

func (sc acquireScope) allows(repo string) bool {
	if !sc.restricted {
		return true
	}
	return slices.Contains(sc.allowed, strings.ToLower(repo))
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
		Repo       string `json:"repo"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, mcp.NewRPCError(mcp.CodeInvalidParams, "invalid acquire_review arguments", nil)
	}
	reqRepo := strings.ToLower(strings.TrimSpace(args.Repo))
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
		scope, replay, err := s.resolveAcquireScopeTx(ctx, tx, p.ID, args.AcquireRef, reqRepo, now)
		if err != nil {
			return err
		}
		if replay != nil {
			resp = replay
			return nil
		}
		if scope.idle {
			resp = map[string]any{"action": ActionIdle}
			return nil
		}
		resp, err = s.claimNextTaskTx(ctx, tx, p, args.AcquireRef, scope, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func subscriptionActiveTx(ctx context.Context, tx pgx.Tx, principalID int64, subID string, now time.Time) (bool, error) {
	var (
		state   string
		refresh *time.Time
	)
	err := tx.QueryRow(ctx, `SELECT state, refresh_before FROM ai_mcp_subscriptions WHERE id=$1 AND principal_id=$2`,
		subID, principalID).Scan(&state, &refresh)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state == "active" && (refresh == nil || refresh.After(now)), nil
}

func (s *Service) resolveAcquireScopeTx(
	ctx context.Context, tx pgx.Tx, principalID int64, acquireRef, reqRepo string, now time.Time,
) (acquireScope, map[string]any, error) {
	var (
		mappedAttempt *int64
		subID         *string
		refRepoFilter string
		invalidated   bool
	)
	err := tx.QueryRow(ctx, `SELECT attempt_id, subscription_id, repo_filter, invalidated FROM ai_cloud_acquire_refs
		WHERE principal_id=$1 AND acquire_ref=$2 FOR UPDATE`, principalID, acquireRef).
		Scan(&mappedAttempt, &subID, &refRepoFilter, &invalidated)
	if err == nil {
		if mappedAttempt != nil {
			replay, rerr := s.reconcileAttemptTx(ctx, tx, principalID, *mappedAttempt, 0, "", now)
			if rerr == nil && reqRepo != "" && !strings.EqualFold(fmt.Sprint(replay["repository"]), reqRepo) {
				return acquireScope{}, nil, mcp.NewRPCError(mcp.CodeConflict, "repo does not match bound attempt repository", map[string]any{"code": "repo_scope_mismatch"})
			}
			return acquireScope{}, replay, rerr
		}
		sc, serr := s.resolvePreIssuedScopeTx(ctx, tx, principalID, subID, strings.ToLower(strings.TrimSpace(refRepoFilter)), reqRepo, invalidated, now)
		return sc, nil, serr
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return acquireScope{}, nil, err
	}
	return s.resolveSubscribedScopeTx(ctx, tx, principalID, reqRepo, now)
}

func (s *Service) resolvePreIssuedScopeTx(
	ctx context.Context, tx pgx.Tx, principalID int64, subID *string, refRepo, reqRepo string, invalidated bool, now time.Time,
) (acquireScope, error) {
	if reqRepo != "" && refRepo != "" && reqRepo != refRepo {
		return acquireScope{}, mcp.NewRPCError(mcp.CodeForbidden, "repo does not match acquire_ref scope", map[string]any{"code": "repo_scope_mismatch"})
	}
	if invalidated {
		return acquireScope{idle: true}, nil
	}
	if subID != nil {
		active, err := subscriptionActiveTx(ctx, tx, principalID, *subID, now)
		if err != nil {
			return acquireScope{}, err
		}
		if !active {
			return acquireScope{idle: true}, nil
		}
	}
	subScope, _, err := s.resolveSubscribedScopeTx(ctx, tx, principalID, "", now)
	if err != nil {
		return acquireScope{}, err
	}
	if subScope.idle {
		return acquireScope{idle: true}, nil
	}
	if refRepo != "" && subScope.restricted && !slices.Contains(subScope.allowed, refRepo) {
		return acquireScope{idle: true}, nil
	}
	if reqRepo != "" && subScope.restricted && !slices.Contains(subScope.allowed, reqRepo) {
		return acquireScope{}, mcp.NewRPCError(mcp.CodeForbidden, "repo is not covered by active review.ready subscription", map[string]any{"code": "repo_scope_mismatch"})
	}
	sc := acquireScope{preIssued: true, subID: subID}
	if chosen := cmp.Or(refRepo, reqRepo); chosen != "" {
		sc.restricted = true
		sc.allowed = []string{chosen}
		sc.repoFilter = chosen
	} else {
		sc.restricted = subScope.restricted
		sc.allowed = subScope.allowed
		sc.repoFilter = subScope.repoFilter
	}
	return sc, nil
}

type subEntry struct {
	id     string
	filter string
}

func applyActiveSubscriptions(sc *acquireScope, activeSubs []subEntry) {
	hasWildcard := false
	for _, sub := range activeSubs {
		nf := strings.ToLower(strings.TrimSpace(sub.filter))
		if nf == "" {
			hasWildcard = true
			break
		}
		if !slices.Contains(sc.allowed, nf) {
			sc.allowed = append(sc.allowed, nf)
		}
	}
	if hasWildcard {
		sc.allowed = nil
	} else {
		sc.restricted = true
	}
	if len(activeSubs) == 1 {
		id := activeSubs[0].id
		sc.subID = &id
	}
}

func matchSubID(activeSubs []subEntry, reqRepo string) *string {
	var matched string
	for _, sub := range activeSubs {
		if strings.ToLower(strings.TrimSpace(sub.filter)) != reqRepo {
			continue
		}
		if matched != "" {
			return nil
		}
		matched = sub.id
	}
	if matched == "" {
		return nil
	}
	return &matched
}

func (s *Service) resolveSubscribedScopeTx(
	ctx context.Context, tx pgx.Tx, principalID int64, reqRepo string, now time.Time,
) (acquireScope, map[string]any, error) {
	var totalSubs int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM ai_mcp_subscriptions
		WHERE principal_id=$1 AND event_name=$2`, principalID, EventReviewReady).Scan(&totalSubs); err != nil {
		return acquireScope{}, nil, err
	}
	sc := acquireScope{}
	var activeSubs []subEntry
	if totalSubs > 0 {
		rows, err := tx.Query(ctx, `SELECT id, repo_filter FROM ai_mcp_subscriptions
			WHERE principal_id=$1 AND event_name=$2 AND state='active'
			  AND (refresh_before IS NULL OR refresh_before > $3)`, principalID, EventReviewReady, now)
		if err != nil {
			return acquireScope{}, nil, err
		}
		activeSubs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (subEntry, error) {
			var it subEntry
			err := r.Scan(&it.id, &it.filter)
			return it, err
		})
		if err != nil {
			return acquireScope{}, nil, err
		}
		if len(activeSubs) == 0 {
			sc.idle = true
			return sc, nil, nil
		}
		applyActiveSubscriptions(&sc, activeSubs)
	}
	if reqRepo == "" {
		if sc.restricted && len(sc.allowed) == 1 {
			sc.repoFilter = sc.allowed[0]
		}
		return sc, nil, nil
	}
	if sc.restricted && !slices.Contains(sc.allowed, reqRepo) {
		return acquireScope{}, nil, mcp.NewRPCError(mcp.CodeForbidden, "repo is not covered by active review.ready subscription", map[string]any{"code": "repo_scope_mismatch"})
	}
	sc.restricted = true
	sc.allowed = []string{reqRepo}
	sc.repoFilter = reqRepo
	if len(activeSubs) > 1 {
		sc.subID = matchSubID(activeSubs, reqRepo)
	}
	return sc, nil, nil
}

type readyCandidate struct {
	id, repoID, epoch                int64
	repoName, mode, headRef, headSHA string
	baseRef, baseSHA, scopeRef       string
	policyRef, rulesCommit           string
	rulesDigest, instructions        string
	prNum, maxConc, bindSec, timeSec int
	graceSec, readyGen               int
	priority                         int
	orderAt                          time.Time
	policyRaw, priorRaw, ciRaw       []byte
	allowedRepos                     []string
}

func queryReadyBatchTx(ctx context.Context, tx pgx.Tx, hasCursor bool, curPri int, curOrder time.Time, curID int64) ([]readyCandidate, error) {
	rows, err := tx.Query(ctx, `SELECT id, repo_id, repo_name, mode, pr_number, head_ref, head_sha, base_ref, base_sha,
			max_concurrency, bind_timeout_seconds, timeout_seconds, result_grace_seconds,
			requested_policy, scope_ref, policy_ref, rules_commit, rules_digest,
			instructions, allowed_repos, prior_findings, ci_snapshot, ready_gen, epoch,
			priority, coalesce(ready_at, created_at)
		FROM ai_cloud_tasks
		WHERE state='ready'
		  AND (
		    NOT $1
		    OR priority < $2
		    OR (priority = $2 AND coalesce(ready_at, created_at) > $3)
		    OR (priority = $2 AND coalesce(ready_at, created_at) = $3 AND id > $4)
		  )
		ORDER BY priority DESC, coalesce(ready_at, created_at) ASC, id ASC
		LIMIT $5 FOR UPDATE SKIP LOCKED`,
		hasCursor, curPri, curOrder, curID, claimBatchSize)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (readyCandidate, error) {
		var c readyCandidate
		err := r.Scan(&c.id, &c.repoID, &c.repoName, &c.mode, &c.prNum, &c.headRef, &c.headSHA, &c.baseRef, &c.baseSHA,
			&c.maxConc, &c.bindSec, &c.timeSec, &c.graceSec,
			&c.policyRaw, &c.scopeRef, &c.policyRef, &c.rulesCommit, &c.rulesDigest,
			&c.instructions, &c.allowedRepos, &c.priorRaw, &c.ciRaw, &c.readyGen, &c.epoch,
			&c.priority, &c.orderAt)
		return c, err
	})
}

func (s *Service) claimNextTaskTx(
	ctx context.Context, tx pgx.Tx, p *Principal, acquireRef string, scope acquireScope, now time.Time,
) (map[string]any, error) {
	var (
		hasCursor       bool
		curPri          int
		curOrder        time.Time
		curID           int64
		missingEnvRepos []string
	)
	for {
		cands, err := queryReadyBatchTx(ctx, tx, hasCursor, curPri, curOrder, curID)
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			return s.idleOrMissingEnv(p, missingEnvRepos), nil
		}
		for _, c := range cands {
			resp, claimed, missingEnv, err := s.tryClaimCandidateTx(ctx, tx, p, acquireRef, scope, c, now)
			if err != nil {
				return nil, err
			}
			if claimed {
				return resp, nil
			}
			if missingEnv && !slices.Contains(missingEnvRepos, c.repoName) {
				missingEnvRepos = append(missingEnvRepos, c.repoName)
			}
		}
		if len(cands) < claimBatchSize {
			return s.idleOrMissingEnv(p, missingEnvRepos), nil
		}
		last := cands[len(cands)-1]
		hasCursor = true
		curPri = last.priority
		curOrder = last.orderAt
		curID = last.id
	}
}

func (s *Service) idleOrMissingEnv(p *Principal, missingEnvRepos []string) map[string]any {
	if len(missingEnvRepos) == 0 {
		return map[string]any{"action": ActionIdle}
	}
	s.log.Warn("cloudreview acquire skipped: missing environment binding",
		"stage", "acquire_review",
		"reason", "missing_environment_binding",
		"subject", p.Subject,
		"repos", missingEnvRepos,
	)
	return map[string]any{
		"action":                    ActionIdle,
		"reason":                    "missing_environment_binding",
		"missing_environment_repos": missingEnvRepos,
		"diagnostic":                fmt.Sprintf("MCP 主体 %q 尚未为仓库 %s 绑定 Codex Cloud environment_id；OAuth 连接已生效，但绑定云执行环境后才能领取启动审计任务", p.Subject, strings.Join(missingEnvRepos, ", ")),
	}
}

func recordSkipReasonTx(ctx context.Context, tx pgx.Tx, taskID int64, reason string) {
	_, _ = tx.Exec(ctx, `UPDATE ai_cloud_tasks SET last_skip_reason=$2 WHERE id=$1 AND last_skip_reason IS DISTINCT FROM $2`, taskID, reason)
}

func blockTaskTx(ctx context.Context, tx pgx.Tx, taskID int64, reason string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='blocked', state_reason=$2, updated_at=$3 WHERE id=$1`,
		taskID, reason, now)
	return err
}

func (s *Service) tryClaimCandidateTx(
	ctx context.Context, tx pgx.Tx, p *Principal, acquireRef string, scope acquireScope, c readyCandidate, now time.Time,
) (map[string]any, bool, bool, error) {
	if !scope.allows(c.repoName) {
		recordSkipReasonTx(ctx, tx, c.id, "subscription_repo_filtered")
		return nil, false, false, nil
	}
	env, ok := p.envForRepo(c.repoName)
	if !ok {
		recordSkipReasonTx(ctx, tx, c.id, "missing_environment_binding")
		return nil, false, true, nil
	}
	if err := store.LockXact(ctx, tx, fmt.Sprintf("kiln:ai-cloud-quota:%d", c.repoID)); err != nil {
		return nil, false, false, err
	}
	var running int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM ai_cloud_tasks WHERE repo_id=$1 AND state='running'`, c.repoID).Scan(&running); err != nil {
		return nil, false, false, err
	}
	if running >= c.maxConc {
		recordSkipReasonTx(ctx, tx, c.id, fmt.Sprintf("repo_concurrency_limit:%d", c.maxConc))
		return nil, false, false, nil
	}
	var pol Policy
	if err := json.Unmarshal(c.policyRaw, &pol); err != nil {
		return nil, false, false, err
	}
	if err := ValidatePolicyCombination(s.models, pol); err != nil {
		return nil, false, false, blockTaskTx(ctx, tx, c.id, err.Error(), now)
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
	briefIn := BriefInput{
		TaskID:         c.id,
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
	}
	brief, err := RenderTaskBrief(briefIn)
	if err != nil {
		return nil, false, false, blockTaskTx(ctx, tx, c.id, "brief_incomplete:"+err.Error(), now)
	}
	snap := PolicySnapshot{Requested: pol}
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
		return nil, false, false, err
	}
	briefIn.AttemptID = attemptID
	brief, _ = RenderTaskBrief(briefIn)
	sanitizedBrief := ScrubUploadTokens(brief)
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET task_brief=$2, task_brief_digest=$3 WHERE id=$1`,
		attemptID, sanitizedBrief, sha256Hex([]byte(sanitizedBrief))); err != nil {
		return nil, false, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state='running', state_reason='acquired', last_skip_reason='', epoch=$2,
		    attempt_count=attempt_count+1, current_attempt_id=$3, started_at=coalesce(started_at, $4), updated_at=$4
		WHERE id=$1`, c.id, nextEpoch, attemptID, now); err != nil {
		return nil, false, false, err
	}
	if err := bindAcquireRefTx(ctx, tx, p.ID, acquireRef, attemptID, scope, now); err != nil {
		return nil, false, false, err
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
		uploadTTL := time.Duration(c.bindSec+c.timeSec+c.graceSec) * time.Second
		if uploadTTL <= 0 {
			uploadTTL = DefaultUploadTTL
		}
		if s.cfg.UploadTTL > 0 {
			uploadTTL = s.cfg.UploadTTL
		}
		exp := now.Add(uploadTTL)
		if _, err := tx.Exec(ctx, `INSERT INTO ai_cloud_uploads (
				slot_id, attempt_id, epoch, principal_id, token_hash, expires_at, max_bytes, max_puts, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			uploadSlot, attemptID, nextEpoch, p.ID, sha256Bytes([]byte(uploadToken)), exp,
			s.cfg.UploadMaxBytes, s.cfg.UploadMaxPuts, now); err != nil {
			return nil, false, false, err
		}
		resp["upload_target"] = map[string]any{
			"method":     http.MethodPut,
			"url":        uploadTarget,
			"expires_at": exp.UTC().Format(time.RFC3339),
			"max_bytes":  s.cfg.UploadMaxBytes,
			"max_puts":   s.cfg.UploadMaxPuts,
		}
	}
	return resp, true, false, nil
}

func bindAcquireRefTx(ctx context.Context, tx pgx.Tx, principalID int64, acquireRef string, attemptID int64, scope acquireScope, now time.Time) error {
	if scope.preIssued {
		_, err := tx.Exec(ctx, `UPDATE ai_cloud_acquire_refs SET attempt_id=$3 WHERE principal_id=$1 AND acquire_ref=$2`,
			principalID, acquireRef, attemptID)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO ai_cloud_acquire_refs (principal_id, acquire_ref, attempt_id, subscription_id, repo_filter, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)`, principalID, acquireRef, attemptID, scope.subID, scope.repoFilter, now)
	return err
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

type lockedAttempt struct {
	taskID, ownerID, attEpoch, repoID int64
	repoName, mode, envID, workdir    string
	idempotencyKey, briefDigest       string
	scopeRef, policyRef, phase        string
	corrID, archiveState, failCode    string
	headSHA, baseSHA, sessionURL      string
	taskState, taskReason             string
	taskEpoch                         int64
	taskCurrentAttemptID              *int64
	boundSession                      *string
	bindDeadline                      time.Time
	execDeadline, graceDeadline       *time.Time
	polSnapRaw                        []byte
	timeoutSec, graceSec              int
	lostCount, lostRetries, readyGen  int
	finalKey, subDigest               *string
	resultAckRaw                      []byte
	cancelReq                         bool
}

func (st lockedAttempt) isCurrentActive(attemptID int64) bool {
	return !st.cancelReq &&
		st.taskState == TaskRunning &&
		st.taskCurrentAttemptID != nil &&
		*st.taskCurrentAttemptID == attemptID &&
		st.taskEpoch == st.attEpoch &&
		(st.phase == PhaseStarting || st.phase == PhaseRunning)
}

func loadLockedAttemptAndTaskTx(ctx context.Context, tx pgx.Tx, attemptID int64) (lockedAttempt, error) {
	var st lockedAttempt
	if err := tx.QueryRow(ctx, `SELECT task_id FROM ai_cloud_attempts WHERE id=$1`, attemptID).Scan(&st.taskID); err != nil {
		return lockedAttempt{}, err
	}
	if err := tx.QueryRow(ctx, `SELECT repo_id, repo_name, mode, head_sha, base_sha,
			state, state_reason, epoch, current_attempt_id, cancel_requested,
			timeout_seconds, result_grace_seconds, lost_count, lost_retries, ready_gen
		FROM ai_cloud_tasks WHERE id=$1 FOR UPDATE`, st.taskID).
		Scan(&st.repoID, &st.repoName, &st.mode, &st.headSHA, &st.baseSHA,
			&st.taskState, &st.taskReason, &st.taskEpoch, &st.taskCurrentAttemptID, &st.cancelReq,
			&st.timeoutSec, &st.graceSec, &st.lostCount, &st.lostRetries, &st.readyGen); err != nil {
		return lockedAttempt{}, err
	}
	if err := tx.QueryRow(ctx, `SELECT principal_id, epoch, idempotency_key, correlation_id, environment_id, workdir,
			scope_ref, policy_ref, task_brief_digest, phase, session_id, session_url, bind_deadline, execution_deadline, grace_deadline,
			policy_snapshot, final_key, submission_digest, result_ack, archive_state, failure_code
		FROM ai_cloud_attempts WHERE id=$1 FOR UPDATE`, attemptID).
		Scan(&st.ownerID, &st.attEpoch, &st.idempotencyKey, &st.corrID, &st.envID, &st.workdir,
			&st.scopeRef, &st.policyRef, &st.briefDigest, &st.phase, &st.boundSession, &st.sessionURL, &st.bindDeadline, &st.execDeadline, &st.graceDeadline,
			&st.polSnapRaw, &st.finalKey, &st.subDigest, &st.resultAckRaw, &st.archiveState, &st.failCode); err != nil {
		return lockedAttempt{}, err
	}
	return st, nil
}

func ensureSessionAvailableTx(ctx context.Context, tx pgx.Tx, principalID, attemptID int64, sessionID string) error {
	var other int64
	err := tx.QueryRow(ctx, `SELECT id FROM ai_cloud_attempts WHERE principal_id=$1 AND session_id=$2 AND id<>$3`,
		principalID, sessionID, attemptID).Scan(&other)
	if err == nil {
		return mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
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
		st, err := loadLockedAttemptAndTaskTx(ctx, tx, args.AttemptID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (st.ownerID != p.ID || st.attEpoch != args.Epoch || st.corrID != args.CorrelationID)) {
			return mcp.NewRPCError(mcp.CodeConflict, "stale or mismatched attempt binding", map[string]any{"code": "stale_epoch"})
		}
		if err != nil {
			return err
		}
		if args.Lifecycle == "archive_requested" || args.Lifecycle == "archived" || args.Lifecycle == "archive_failed" {
			resp, err = s.handleArchiveSyncTx(ctx, tx, args.AttemptID, st.phase, st.archiveState, st.boundSession, args.SessionID, args.Lifecycle, args.ArchiveError, now)
			return err
		}
		if !st.isCurrentActive(args.AttemptID) {
			resp, err = s.recordInactiveSessionTx(ctx, tx, args, st)
			return err
		}
		if args.SessionID == "" {
			return mcp.NewRPCError(mcp.CodeInvalidParams, "session_id is required when binding or updating session", nil)
		}
		if st.boundSession != nil && *st.boundSession != args.SessionID {
			return mcp.NewRPCError(mcp.CodeConflict, "attempt is already bound to a different session_id", map[string]any{"code": "session_mismatch"})
		}
		if st.phase == PhaseStarting {
			resp, err = s.bindSessionTx(ctx, tx, args, st, now)
			return err
		}
		resp, err = s.syncRunningSessionTx(ctx, tx, args, st, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func (s *Service) recordInactiveSessionTx(ctx context.Context, tx pgx.Tx, args syncSessionArgs, st lockedAttempt) (map[string]any, error) {
	if st.boundSession != nil && args.SessionID != "" && *st.boundSession != args.SessionID {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "attempt is already bound to a different session_id", map[string]any{"code": "session_mismatch"})
	}
	sid := ""
	if st.boundSession != nil {
		sid = *st.boundSession
	}
	if sid == "" && args.SessionID != "" {
		if err := ensureSessionAvailableTx(ctx, tx, st.ownerID, args.AttemptID, args.SessionID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET session_id=$2, session_url=$3 WHERE id=$1 AND session_id IS NULL`,
			args.AttemptID, args.SessionID, args.SessionURL); err != nil {
			if strings.Contains(err.Error(), "ai_cloud_attempts_session") {
				return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
			}
			return nil, err
		}
		sid = args.SessionID
	}
	return map[string]any{
		"action":        ActionStop,
		"attempt_id":    args.AttemptID,
		"epoch":         st.attEpoch,
		"phase":         st.phase,
		"task_state":    st.taskState,
		"reason":        st.taskReason,
		"failure_code":  st.failCode,
		"session_id":    sid,
		"archive_state": st.archiveState,
	}, nil
}

func (s *Service) syncRunningSessionTx(ctx context.Context, tx pgx.Tx, args syncSessionArgs, st lockedAttempt, now time.Time) (map[string]any, error) {
	var snap *PolicySnapshot
	if args.DeclaredSelection != nil || len(args.Evidence) > 0 {
		var parsed PolicySnapshot
		if err := json.Unmarshal(st.polSnapRaw, &parsed); err != nil {
			return nil, err
		}
		ok, unverified, blockReason := VerifySessionPolicy(parsed.Requested, args.DeclaredSelection, args.Evidence)
		parsed.Declared = args.DeclaredSelection
		parsed.Evidence = args.Evidence
		parsed.UnverifiedFields = unverified
		parsed.Verified = ok && len(unverified) == 0
		parsed.BlockReason = blockReason
		if !ok {
			return s.blockPolicyTx(ctx, tx, st, args.AttemptID, *st.boundSession, st.sessionURL, parsed, blockReason, now)
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET policy_snapshot=$2 WHERE id=$1`, args.AttemptID, mustJSON(parsed)); err != nil {
			return nil, err
		}
		snap = &parsed
	}
	resp, err := s.updateProgressTx(ctx, tx, args.AttemptID, st.attEpoch, *st.boundSession, st.execDeadline, st.graceDeadline, args.Progress, now)
	if err == nil && snap != nil {
		resp["policy_snapshot"] = *snap
	}
	return resp, err
}

func (s *Service) bindSessionTx(
	ctx context.Context, tx pgx.Tx, args syncSessionArgs, st lockedAttempt, now time.Time,
) (map[string]any, error) {
	if err := ensureSessionAvailableTx(ctx, tx, st.ownerID, args.AttemptID, args.SessionID); err != nil {
		return nil, err
	}
	if now.After(st.bindDeadline) {
		return s.isolateExpiredBindTx(ctx, tx, args, st, now)
	}
	var snap PolicySnapshot
	if err := json.Unmarshal(st.polSnapRaw, &snap); err != nil {
		return nil, err
	}
	ok, unverified, blockReason := VerifySessionPolicy(snap.Requested, args.DeclaredSelection, args.Evidence)
	snap.Declared = args.DeclaredSelection
	snap.Evidence = args.Evidence
	snap.UnverifiedFields = unverified
	snap.Verified = ok && len(unverified) == 0
	snap.BlockReason = blockReason
	if !ok {
		return s.blockPolicyTx(ctx, tx, st, args.AttemptID, args.SessionID, args.SessionURL, snap, blockReason, now)
	}
	execDL := now.Add(time.Duration(st.timeoutSec) * time.Second)
	graceDL := execDL.Add(time.Duration(st.graceSec) * time.Second)
	prog := []byte("{}")
	if len(args.Progress) > 0 {
		var serr error
		prog, serr = scrubJSONBytes(mustJSON(args.Progress))
		if serr != nil {
			return nil, serr
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='running', session_id=$2, session_url=$3, bound_at=$4,
		    execution_deadline=$5, grace_deadline=$6, policy_snapshot=$7, progress=$8
		WHERE id=$1 AND phase='starting'`,
		args.AttemptID, args.SessionID, args.SessionURL, now, execDL, graceDL, mustJSON(snap), prog); err != nil {
		if strings.Contains(err.Error(), "ai_cloud_attempts_session") {
			return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
		}
		return nil, err
	}
	return map[string]any{
		"action":             ActionResumeSession,
		"attempt_id":         args.AttemptID,
		"epoch":              st.attEpoch,
		"session_id":         args.SessionID,
		"execution_deadline": execDL.UTC().Format(time.RFC3339),
		"grace_deadline":     graceDL.UTC().Format(time.RFC3339),
		"policy_snapshot":    snap,
	}, nil
}

func (s *Service) isolateExpiredBindTx(
	ctx context.Context, tx pgx.Tx, args syncSessionArgs, st lockedAttempt, now time.Time,
) (map[string]any, error) {
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='failed', launch_granted=false, session_id=$2, session_url=$3,
		    failure_stage='bind', failure_code='infra.bind_timeout',
		    failure_message='session bind deadline expired; stale launch isolated',
		    quota_leak_warned=true, finished_at=$4
		WHERE id=$1 AND phase='starting'`, args.AttemptID, args.SessionID, args.SessionURL, now); err != nil {
		if strings.Contains(err.Error(), "ai_cloud_attempts_session") {
			return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
		}
		return nil, err
	}
	if err := s.enqueueCancelledTx(ctx, tx, st.repoName, args.AttemptID, st.attEpoch, args.SessionID, "bind_timeout", now); err != nil {
		return nil, err
	}
	if !st.cancelReq && st.lostCount < st.lostRetries {
		nextLost := st.lostCount + 1
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
			SET state='ready', state_reason=$2, lost_count=$3, ready_gen=$4, ready_at=$5, last_notified_at=$5, updated_at=$5
			WHERE id=$1`,
			st.taskID, fmt.Sprintf("bind_timeout_requeued:%d/%d", nextLost, st.lostRetries), nextLost, st.readyGen+1, now); err != nil {
			return nil, err
		}
		if err := s.enqueueReadyTx(ctx, tx, st.repoName, now); err != nil {
			return nil, err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
			SET state='failed', state_reason='bind_timeout_exhausted', finished_at=$2, updated_at=$2
			WHERE id=$1`, st.taskID, now); err != nil {
			return nil, err
		}
		if err := s.notifyIfNextReadyTx(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"action":        ActionStop,
		"attempt_id":    args.AttemptID,
		"epoch":         st.attEpoch,
		"session_id":    args.SessionID,
		"archive_state": st.archiveState,
		"reason":        "bind_deadline_expired",
	}, nil
}

func (s *Service) blockPolicyTx(
	ctx context.Context, tx pgx.Tx, st lockedAttempt, attemptID int64,
	sessionID, sessionURL string, snap PolicySnapshot, blockReason string, now time.Time,
) (map[string]any, error) {
	tag, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state='failed', state_reason=$2, finished_at=$3, updated_at=$3
		WHERE id=$1 AND current_attempt_id=$4 AND epoch=$5 AND state='running'`,
		st.taskID, blockReason, now, attemptID, st.attEpoch)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "attempt is no longer active for task", map[string]any{"code": "stale_attempt"})
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='failed', launch_granted=false,
		    session_id=coalesce(session_id, nullif($2, '')),
		    session_url=CASE WHEN session_url='' THEN $3 ELSE session_url END,
		    bound_at=coalesce(bound_at, $4),
		    policy_snapshot=$5,
		    failure_stage='policy_verification', failure_code='policy_blocked',
		    failure_message=$6, finished_at=$4
		WHERE id=$1 AND phase IN ('starting','running')`, attemptID, sessionID, sessionURL, now, mustJSON(snap), blockReason); err != nil {
		if strings.Contains(err.Error(), "ai_cloud_attempts_session") {
			return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id is already bound to another attempt", map[string]any{"code": "session_in_use"})
		}
		return nil, err
	}
	if err := s.enqueueCancelledTx(ctx, tx, st.repoName, attemptID, st.attEpoch, sessionID, "policy_blocked", now); err != nil {
		return nil, err
	}
	if err := s.notifyIfNextReadyTx(ctx, tx, now); err != nil {
		return nil, err
	}
	return map[string]any{
		"action":          ActionStop,
		"attempt_id":      attemptID,
		"epoch":           st.attEpoch,
		"session_id":      sessionID,
		"archive_state":   st.archiveState,
		"policy_snapshot": snap,
		"reason":          blockReason,
	}, nil
}

func (s *Service) updateProgressTx(
	ctx context.Context, tx pgx.Tx, attemptID, attEpoch int64,
	sessionID string, execDeadline, graceDeadline *time.Time, progress map[string]any, now time.Time,
) (map[string]any, error) {
	if graceDeadline != nil && now.After(*graceDeadline) {
		return map[string]any{
			"action":             ActionStop,
			"attempt_id":         attemptID,
			"epoch":              attEpoch,
			"session_id":         sessionID,
			"execution_deadline": execDeadline.UTC().Format(time.RFC3339),
			"grace_deadline":     graceDeadline.UTC().Format(time.RFC3339),
			"reason":             "grace_deadline_expired",
		}, nil
	}
	resp := map[string]any{
		"action":             ActionResumeSession,
		"attempt_id":         attemptID,
		"epoch":              attEpoch,
		"session_id":         sessionID,
		"execution_deadline": execDeadline.UTC().Format(time.RFC3339),
		"grace_deadline":     graceDeadline.UTC().Format(time.RFC3339),
	}
	if execDeadline != nil && now.After(*execDeadline) {
		resp["action"] = ActionReconcile
		resp["notice"] = "execution_deadline_reached_only_final_result_accepted"
		return resp, nil
	}
	if len(progress) > 0 {
		scrubbed, err := scrubJSONBytes(mustJSON(progress))
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts SET progress=$2 WHERE id=$1`, attemptID, scrubbed); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (s *Service) handleArchiveSyncTx(ctx context.Context, tx pgx.Tx, attemptID int64, phase, curArchiveState string, boundSession *string, reqSession, lifecycle, archiveErr string, now time.Time) (map[string]any, error) {
	if phase != PhaseSucceeded && phase != PhaseFailed && phase != PhaseTimedOut && phase != PhaseCancelled {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "cannot archive non-terminal attempt", map[string]any{"code": "attempt_not_terminal"})
	}
	if boundSession == nil || *boundSession == "" {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "cannot archive attempt without persisted session_id", map[string]any{"code": "missing_session"})
	}
	if reqSession != "" && reqSession != *boundSession {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id mismatch on archive", map[string]any{"code": "session_mismatch"})
	}
	if curArchiveState == ArchiveArchived {
		return map[string]any{
			"action":        ActionStop,
			"archive_ack":   true,
			"archive_state": ArchiveArchived,
			"attempt_id":    attemptID,
			"session_id":    *boundSession,
			"replayed":      true,
		}, nil
	}
	switch lifecycle {
	case "archive_requested":
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
			SET archive_state='confirmed', archive_confirmed_at=coalesce(archive_confirmed_at, $2)
			WHERE id=$1 AND archive_state <> 'archived'`, attemptID, now); err != nil {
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
			WHERE id=$1 AND archive_state <> 'archived'`, attemptID, now); err != nil {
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
		cleanErr := scrubCloudText(archiveErr)
		if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
			SET archive_state='failed', archive_attempts=archive_attempts+1, archive_error=$2
			WHERE id=$1 AND archive_state <> 'archived'`, attemptID, cleanErr); err != nil {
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
		st, err := loadLockedAttemptAndTaskTx(ctx, tx, args.AttemptID)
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
		if err := validateSubmitState(st, args, now); err != nil {
			return err
		}
		out, err := s.resolveSubmitOutcomeTx(ctx, tx, p, st, args, now)
		if err != nil {
			return err
		}
		if out.retryableErr != nil {
			return out.retryableErr
		}
		resp, err = s.persistSubmitOutcomeTx(ctx, tx, p, st, args.AttemptID, digest, out, now)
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

func replayFinalizedAttempt(st lockedAttempt, digest string) (map[string]any, error) {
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

func validateSubmitState(st lockedAttempt, args submitReviewArgs, now time.Time) error {
	if st.cancelReq || st.phase == PhaseCancelled || st.taskState == TaskCancelled {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt has been cancelled or superseded", map[string]any{"code": "cancelled"})
	}
	if st.phase == PhaseTimedOut || st.taskState == TaskTimedOut {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt has timed out", map[string]any{"code": "timed_out"})
	}
	if st.taskCurrentAttemptID == nil || *st.taskCurrentAttemptID != args.AttemptID || st.taskEpoch != st.attEpoch || st.taskState != TaskRunning {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt is no longer active for task", map[string]any{"code": "stale_attempt"})
	}
	if args.Failure != nil && args.Failure.Stage == PreStartFailed {
		if st.phase != PhaseStarting || st.boundSession != nil {
			return mcp.NewRPCError(mcp.CodeConflict, "pre_start_failed is only accepted before session binding", map[string]any{"code": "invalid_phase"})
		}
		if now.After(st.bindDeadline) {
			return mcp.NewRPCError(mcp.CodeConflict, "bind deadline expired", map[string]any{"code": "bind_expired"})
		}
		return nil
	}
	if st.phase != PhaseRunning || st.boundSession == nil {
		return mcp.NewRPCError(mcp.CodeConflict, "attempt is not in running phase with a bound session", map[string]any{"code": "invalid_phase"})
	}
	return checkSubmitWindow(st, args.CompletedAt, now)
}

func checkSubmitWindow(st lockedAttempt, completedAtRaw string, now time.Time) error {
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

func verifySubmitScope(st lockedAttempt, args submitReviewArgs) error {
	if st.boundSession == nil || args.SessionID == "" || args.SessionID != *st.boundSession {
		return mcp.NewRPCError(mcp.CodeConflict, "session_id missing or does not match bound session", map[string]any{"code": "session_mismatch"})
	}
	if args.RepoID != 0 && args.RepoID != st.repoID {
		return mcp.NewRPCError(mcp.CodeConflict, "repo_id mismatch", map[string]any{"code": "scope_mismatch"})
	}
	if args.EnvironmentID != "" && args.EnvironmentID != st.envID {
		return mcp.NewRPCError(mcp.CodeConflict, "environment_id mismatch", map[string]any{"code": "env_mismatch"})
	}
	if args.ReviewedHeadSHA == "" || args.ReviewedHeadSHA != st.headSHA {
		return mcp.NewRPCError(mcp.CodeConflict, "reviewed_head_sha mismatch", map[string]any{"code": "sha_mismatch"})
	}
	if st.mode != ModeManualSnapshot && (args.ReviewedBaseSHA == "" || args.ReviewedBaseSHA != st.baseSHA) {
		return mcp.NewRPCError(mcp.CodeConflict, "reviewed_base_sha mismatch", map[string]any{"code": "base_sha_mismatch"})
	}
	return nil
}

func (s *Service) resolveSubmitOutcomeTx(ctx context.Context, tx pgx.Tx, p *Principal, st lockedAttempt, args submitReviewArgs, now time.Time) (submitOutcome, error) {
	switch {
	case args.Failure != nil:
		return buildFailureOutcome(st, args)
	case args.CompactReport != nil:
		return buildCompactOutcome(st, args)
	default:
		return s.buildReceiptOutcomeTx(ctx, tx, p, st, args, now)
	}
}

func buildFailureOutcome(st lockedAttempt, args submitReviewArgs) (submitOutcome, error) {
	if args.Verdict != "" {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeInvalidParams, "verdict must be empty when submitting failure", nil)
	}
	if args.Failure.Stage != PreStartFailed && args.Failure.Stage != "execution_failed" {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeInvalidParams, "failure.stage must be pre_start_failed or execution_failed", map[string]any{"code": "invalid_failure_stage"})
	}
	if strings.TrimSpace(args.Failure.ReasonCode) == "" {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeInvalidParams, "failure.reason_code is required", nil)
	}
	if args.Failure.Stage == PreStartFailed && args.SessionID != "" {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "pre_start_failed must not carry session_id", map[string]any{"code": "session_mismatch"})
	}
	if st.boundSession == nil && args.SessionID != "" {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "session_id provided for unbound attempt", map[string]any{"code": "session_mismatch"})
	}
	if st.boundSession != nil && args.SessionID != "" && args.SessionID != *st.boundSession {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "session_id does not match bound session", map[string]any{"code": "session_mismatch"})
	}
	if err := verifyOptionalFailureScope(st, args); err != nil {
		return submitOutcome{}, err
	}
	missing := make([]string, len(args.Failure.MissingConditions))
	for i, item := range args.Failure.MissingConditions {
		missing[i] = scrubCloudText(item)
	}
	return submitOutcome{
		subMode:      SubModeFailure,
		failStage:    args.Failure.Stage,
		failCode:     args.Failure.ReasonCode,
		failMsg:      scrubCloudText(args.Failure.Message),
		missingConds: missing,
		taskState:    TaskFailed,
		attemptPhase: PhaseFailed,
		stateReason:  args.Failure.Stage + ":" + args.Failure.ReasonCode,
		headSHA:      args.ReviewedHeadSHA,
		baseSHA:      args.ReviewedBaseSHA,
	}, nil
}

func verifyOptionalFailureScope(st lockedAttempt, args submitReviewArgs) error {
	if args.RepoID != 0 && args.RepoID != st.repoID {
		return mcp.NewRPCError(mcp.CodeConflict, "repo_id mismatch", map[string]any{"code": "scope_mismatch"})
	}
	if args.EnvironmentID != "" && args.EnvironmentID != st.envID {
		return mcp.NewRPCError(mcp.CodeConflict, "environment_id mismatch", map[string]any{"code": "env_mismatch"})
	}
	if args.ReviewedHeadSHA != "" && args.ReviewedHeadSHA != st.headSHA {
		return mcp.NewRPCError(mcp.CodeConflict, "reviewed_head_sha mismatch", map[string]any{"code": "sha_mismatch"})
	}
	if st.mode != ModeManualSnapshot && args.ReviewedBaseSHA != "" && args.ReviewedBaseSHA != st.baseSHA {
		return mcp.NewRPCError(mcp.CodeConflict, "reviewed_base_sha mismatch", map[string]any{"code": "base_sha_mismatch"})
	}
	return nil
}

func buildCompactOutcome(st lockedAttempt, args submitReviewArgs) (submitOutcome, error) {
	if err := verifySubmitScope(st, args); err != nil {
		return submitOutcome{}, err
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
	origHash := sha256Hex(raw)
	scrubbedRaw, err := scrubJSONBytes(raw)
	if err != nil {
		return submitOutcome{}, err
	}
	taskState, attemptPhase, stateReason := verdictTaskOutcome(rep.Verdict)
	return submitOutcome{
		subMode:      SubModeCompact,
		verdict:      rep.Verdict,
		taskState:    taskState,
		attemptPhase: attemptPhase,
		stateReason:  stateReason,
		rawReport:    scrubbedRaw,
		rawHash:      origHash,
		parsedJSON:   rep.Marshal(),
		headSHA:      args.ReviewedHeadSHA,
		baseSHA:      args.ReviewedBaseSHA,
	}, nil
}

func (s *Service) buildReceiptOutcomeTx(ctx context.Context, tx pgx.Tx, p *Principal, st lockedAttempt, args submitReviewArgs, now time.Time) (submitOutcome, error) {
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
	if err := verifySubmitScope(st, args); err != nil {
		return submitOutcome{}, err
	}
	rep, rerr := validateCloudReport(uRaw, false)
	if rerr != nil {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "uploaded report invalid: "+rerr.Error(), map[string]any{"code": "invalid_report"})
	}
	if args.Verdict != "" && args.Verdict != rep.Verdict {
		return submitOutcome{}, mcp.NewRPCError(mcp.CodeConflict, "declared verdict does not match uploaded report verdict", map[string]any{"code": "verdict_mismatch"})
	}
	scrubbedRaw, err := scrubJSONBytes(uRaw)
	if err != nil {
		return submitOutcome{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_uploads SET consumed_at=$2 WHERE receipt_id=$1`, args.UploadReceipt, now); err != nil {
		return submitOutcome{}, err
	}
	taskState, attemptPhase, stateReason := verdictTaskOutcome(rep.Verdict)
	return submitOutcome{
		subMode:      SubModeReceipt,
		verdict:      rep.Verdict,
		taskState:    taskState,
		attemptPhase: attemptPhase,
		stateReason:  stateReason,
		rawReport:    scrubbedRaw,
		rawHash:      uHash,
		parsedJSON:   rep.Marshal(),
		headSHA:      args.ReviewedHeadSHA,
		baseSHA:      args.ReviewedBaseSHA,
	}, nil
}

func verdictTaskOutcome(verdict string) (taskState, attemptPhase, stateReason string) {
	if verdict == aireport.VerdictNoIssues {
		return TaskSucceeded, PhaseSucceeded, "no_issues"
	}
	return TaskFailed, PhaseFailed, verdict
}

func (s *Service) hasClaimableNextTx(ctx context.Context, tx pgx.Tx, p *Principal, scope acquireScope) (bool, error) {
	if scope.idle {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT t.repo_name
		FROM ai_cloud_tasks t
		WHERE t.state='ready'
		  AND (SELECT count(*) FROM ai_cloud_tasks r WHERE r.repo_id=t.repo_id AND r.state='running') < t.max_concurrency`)
	if err != nil {
		return false, err
	}
	repos, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, repo := range repos {
		if !scope.allows(repo) {
			continue
		}
		if _, ok := p.envForRepo(repo); ok {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) persistSubmitOutcomeTx(
	ctx context.Context, tx pgx.Tx, p *Principal, st lockedAttempt, attemptID int64, digest string, out submitOutcome, now time.Time,
) (map[string]any, error) {
	finalID := fmt.Sprintf("attempt:%d:final", attemptID)
	taskTag, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4
		WHERE id=$1 AND current_attempt_id=$5 AND epoch=$6 AND state='running'`,
		st.taskID, out.taskState, out.stateReason, now, attemptID, st.attEpoch)
	if err != nil {
		return nil, err
	}
	if taskTag.RowsAffected() != 1 {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "attempt is no longer active for task", map[string]any{"code": "stale_attempt"})
	}
	var (
		subID      *string
		repoFilter string
	)
	err = tx.QueryRow(ctx, `SELECT subscription_id, repo_filter FROM ai_cloud_acquire_refs WHERE attempt_id=$1 ORDER BY created_at LIMIT 1`, attemptID).
		Scan(&subID, &repoFilter)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	contScope, err := s.resolvePreIssuedScopeTx(ctx, tx, p.ID, subID, strings.ToLower(strings.TrimSpace(repoFilter)), "", false, now)
	if err != nil {
		return nil, err
	}
	hasNext, err := s.hasClaimableNextTx(ctx, tx, p, contScope)
	if err != nil {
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
		contRef := "cont_" + randtoken.New(16)
		if _, err := tx.Exec(ctx, `INSERT INTO ai_cloud_acquire_refs (principal_id, acquire_ref, attempt_id, subscription_id, repo_filter, created_at)
			VALUES ($1,$2,NULL,$3,$4,$5)`, p.ID, contRef, subID, repoFilter, now); err != nil {
			return nil, err
		}
		ack["continuation_ref"] = contRef
	}
	attTag, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase=$2, launch_granted=false, final_key=$3, submission_digest=$4, submission_mode=$5,
		    verdict=$6, failure_stage=$7, failure_code=$8, failure_message=$9, missing_conditions=$10,
		    reviewed_head_sha=$11, reviewed_base_sha=$12, raw_report=$13, raw_report_sha256=$14,
		    parsed_report=$15, result_ack=$16, finished_at=$17
		WHERE id=$1 AND phase IN ('starting','running') AND final_key IS NULL`,
		attemptID, out.attemptPhase, finalID, digest, out.subMode,
		out.verdict, out.failStage, out.failCode, out.failMsg, nonNilSlice(out.missingConds),
		out.headSHA, out.baseSHA, out.rawReport, out.rawHash,
		out.parsedJSON, mustJSON(ack), now)
	if err != nil {
		return nil, err
	}
	if attTag.RowsAffected() != 1 {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "attempt is no longer active", map[string]any{"code": "stale_attempt"})
	}
	if err := s.notifyIfNextReadyTx(ctx, tx, now); err != nil {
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
	rep = rep.Rewrite(scrubCloudText)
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
		attemptID, idle, rerr := resolveStatusAttemptTx(ctx, tx, p.ID, args.AcquireRef, args.AttemptID, args.Epoch, args.SessionID)
		if rerr != nil {
			return rerr
		}
		if idle {
			resp = map[string]any{"action": ActionIdle}
			return nil
		}
		resp, err = s.reconcileAttemptTx(ctx, tx, p.ID, attemptID, args.Epoch, args.SessionID, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonToolResult(resp, false), nil
}

func resolveStatusAttemptTx(
	ctx context.Context, tx pgx.Tx, principalID int64, acquireRef string, attemptID, epoch int64, sessionID string,
) (resolvedID int64, idle bool, err error) {
	if acquireRef == "" {
		return attemptID, false, nil
	}
	var mappedAttempt *int64
	qerr := tx.QueryRow(ctx, `SELECT attempt_id FROM ai_cloud_acquire_refs
		WHERE principal_id=$1 AND acquire_ref=$2`, principalID, acquireRef).Scan(&mappedAttempt)
	if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
		return 0, false, qerr
	}
	if attemptID > 0 {
		if errors.Is(qerr, pgx.ErrNoRows) || mappedAttempt == nil || *mappedAttempt != attemptID {
			return 0, false, mcp.NewRPCError(mcp.CodeConflict, "acquire_ref does not match attempt_id", map[string]any{"code": "attempt_mismatch"})
		}
		return attemptID, false, nil
	}
	if errors.Is(qerr, pgx.ErrNoRows) || mappedAttempt == nil {
		if epoch > 0 || sessionID != "" {
			return 0, false, mcp.NewRPCError(mcp.CodeConflict, "acquire_ref is not bound to an attempt", map[string]any{"code": "attempt_mismatch"})
		}
		return 0, true, nil
	}
	return *mappedAttempt, false, nil
}

func reconcileAction(st lockedAttempt, attemptID int64, sid string, now time.Time) (action, notice string) {
	switch st.phase {
	case PhaseStarting:
		if st.isCurrentActive(attemptID) && !now.After(st.bindDeadline) {
			return ActionReconcile, ""
		}
	case PhaseRunning:
		if st.isCurrentActive(attemptID) && (st.graceDeadline == nil || !now.After(*st.graceDeadline)) {
			if st.execDeadline != nil && now.After(*st.execDeadline) {
				return ActionReconcile, "execution_deadline_reached_only_final_result_accepted"
			}
			return ActionResumeSession, ""
		}
	default:
		if sid != "" && st.archiveState != ArchiveArchived {
			return ActionArchiveSession, ""
		}
	}
	return ActionStop, ""
}

func restoreResultAck(out map[string]any, raw []byte) {
	if len(raw) == 0 {
		return
	}
	var ack map[string]any
	if json.Unmarshal(raw, &ack) != nil {
		return
	}
	out["result_ack"] = ack["result_ack"]
	out["replayed"] = true
	if v, ok := ack["next_ready_available"]; ok {
		out["next_ready_available"] = v
	}
	if v, ok := ack["continuation_ref"]; ok && v != "" {
		out["continuation_ref"] = v
	}
}

func (s *Service) reconcileAttemptTx(ctx context.Context, tx pgx.Tx, principalID, attemptID, reqEpoch int64, reqSession string, now time.Time) (map[string]any, error) {
	st, err := loadLockedAttemptAndTaskTx(ctx, tx, attemptID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && st.ownerID != principalID) {
		return nil, mcp.NewRPCError(mcp.CodeForbidden, "attempt not found or not owned by principal", nil)
	}
	if err != nil {
		return nil, err
	}
	if reqEpoch > 0 && reqEpoch != st.attEpoch {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "epoch mismatch", map[string]any{"code": "stale_epoch"})
	}
	sid := ""
	if st.boundSession != nil {
		sid = *st.boundSession
	}
	if reqSession != "" && reqSession != sid {
		return nil, mcp.NewRPCError(mcp.CodeConflict, "session_id mismatch", map[string]any{"code": "session_mismatch"})
	}
	action, notice := reconcileAction(st, attemptID, sid, now)
	var snap PolicySnapshot
	if len(st.polSnapRaw) > 0 {
		_ = json.Unmarshal(st.polSnapRaw, &snap)
	}
	out := map[string]any{
		"action":            action,
		"launch_granted":    false,
		"task_id":           st.taskID,
		"attempt_id":        attemptID,
		"epoch":             st.attEpoch,
		"correlation_id":    st.corrID,
		"idempotency_key":   st.idempotencyKey,
		"scope_ref":         st.scopeRef,
		"policy_ref":        st.policyRef,
		"policy_snapshot":   snap,
		"task_brief_digest": st.briefDigest,
		"repo_id":           st.repoID,
		"repository":        st.repoName,
		"environment_id":    st.envID,
		"workdir":           st.workdir,
		"mode":              st.mode,
		"head_sha":          st.headSHA,
		"base_sha":          st.baseSHA,
		"phase":             st.phase,
		"task_state":        st.taskState,
		"reason":            st.taskReason,
		"failure_code":      st.failCode,
		"session_id":        sid,
		"archive_state":     st.archiveState,
		"bind_deadline":     st.bindDeadline.UTC().Format(time.RFC3339),
	}
	if st.sessionURL != "" {
		out["session_url"] = st.sessionURL
	}
	if notice != "" {
		out["notice"] = notice
	}
	if st.execDeadline != nil {
		out["execution_deadline"] = st.execDeadline.UTC().Format(time.RFC3339)
	}
	if st.graceDeadline != nil {
		out["grace_deadline"] = st.graceDeadline.UTC().Format(time.RFC3339)
	}
	restoreResultAck(out, st.resultAckRaw)
	return out, nil
}

var uploadTokenRE = regexp.MustCompile(`(/mcp/uploads/upl_[A-Za-z0-9_-]+\?token=)[A-Za-z0-9_-]+`)

func ScrubUploadTokens(s string) string {
	return uploadTokenRE.ReplaceAllString(s, "${1}<redacted>")
}

func scrubCloudText(s string) string {
	return ScrubUploadTokens(mcp.ScrubSecretText(aireport.ScrubLocalPaths(s)))
}

func scrubJSONBytes(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	return json.Marshal(scrubJSONValue(val))
}

func scrubJSONValue(v any) any {
	switch x := v.(type) {
	case string:
		return scrubCloudText(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = scrubJSONValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[scrubCloudText(k)] = scrubJSONValue(item)
		}
		return out
	default:
		return v
	}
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
	body, status, respErr := s.readValidatedUploadBody(w, r)
	if status != 0 {
		http.Error(w, respErr, status)
		return
	}
	origHash := sha256Hex(body)
	scrubbedBody, err := scrubJSONBytes(body)
	if err != nil {
		http.Error(w, "invalid report JSON", http.StatusBadRequest)
		return
	}
	receiptID := "rcpt_" + randtoken.New(16)
	now := s.now()
	status, respErr, err = s.storeUploadTx(r.Context(), slot, tok, receiptID, scrubbedBody, origHash, len(body), now)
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
		"sha256":         origHash,
		"bytes":          len(body),
	})
}

func (s *Service) readValidatedUploadBody(_ http.ResponseWriter, r *http.Request) ([]byte, int, string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(s.cfg.UploadMaxBytes)+1))
	if err != nil {
		return nil, http.StatusBadRequest, "failed to read upload body"
	}
	if len(body) > s.cfg.UploadMaxBytes {
		return nil, http.StatusRequestEntityTooLarge, "upload exceeds configured max bytes"
	}
	if !utf8.Valid(body) {
		return nil, http.StatusBadRequest, "upload must be valid UTF-8"
	}
	if _, err := aireport.ParseAgent(body); err != nil {
		return nil, http.StatusBadRequest, "invalid report JSON: " + err.Error()
	}
	return body, 0, ""
}

func (s *Service) storeUploadTx(
	ctx context.Context, slot, tok, receiptID string, scrubbedBody []byte, origHash string, origBytes int, now time.Time,
) (int, string, error) {
	var status int
	var respErr string
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		var uAttempt int64
		if err := tx.QueryRow(ctx, `SELECT attempt_id FROM ai_cloud_uploads WHERE slot_id=$1`, slot).Scan(&uAttempt); errors.Is(err, pgx.ErrNoRows) {
			status, respErr = http.StatusNotFound, "upload slot not found"
			return nil
		} else if err != nil {
			return err
		}
		st, err := loadLockedAttemptAndTaskTx(ctx, tx, uAttempt)
		if errors.Is(err, pgx.ErrNoRows) {
			status, respErr = http.StatusNotFound, "upload slot not found"
			return nil
		}
		if err != nil {
			return err
		}
		var (
			uEpoch            int64
			tokenHash         []byte
			expiresAt         time.Time
			maxBytes, maxPuts int
			putCount          int
		)
		if err := tx.QueryRow(ctx, `SELECT epoch, token_hash, expires_at, max_bytes, max_puts, put_count
			FROM ai_cloud_uploads WHERE slot_id=$1 FOR UPDATE`, slot).
			Scan(&uEpoch, &tokenHash, &expiresAt, &maxBytes, &maxPuts, &putCount); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(sha256Bytes([]byte(tok)), tokenHash) != 1 {
			status, respErr = http.StatusUnauthorized, "invalid upload token"
			return nil
		}
		var ownerState string
		if err := tx.QueryRow(ctx, `SELECT state FROM ai_mcp_principals WHERE id=$1`, st.ownerID).Scan(&ownerState); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				status, respErr = http.StatusUnauthorized, "principal revoked"
				return nil
			}
			return err
		}
		if ownerState != "active" {
			status, respErr = http.StatusUnauthorized, "principal revoked"
			return nil
		}
		if now.After(expiresAt) {
			status, respErr = http.StatusGone, "upload slot expired"
			return nil
		}
		if !st.isCurrentActive(uAttempt) || st.attEpoch != uEpoch ||
			(st.phase == PhaseStarting && now.After(st.bindDeadline)) ||
			(st.graceDeadline != nil && now.After(*st.graceDeadline)) {
			status, respErr = http.StatusConflict, "attempt is no longer accepting uploads"
			return nil
		}
		if origBytes > maxBytes {
			status, respErr = http.StatusRequestEntityTooLarge, "upload exceeds slot max_bytes"
			return nil
		}
		if putCount >= maxPuts {
			status, respErr = http.StatusConflict, "upload attempt limit exceeded"
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE ai_cloud_uploads
			SET put_count=put_count+1, receipt_id=$2, raw_report=$3, raw_sha256=$4, uploaded_at=$5
			WHERE slot_id=$1`, slot, receiptID, scrubbedBody, origHash, now)
		return err
	})
	return status, respErr, err
}
