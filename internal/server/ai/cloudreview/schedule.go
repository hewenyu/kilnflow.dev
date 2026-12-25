package cloudreview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	"github.com/hewenyu/kilnflow.dev/internal/devreport"
	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type EnqueueInput struct {
	RepoID             int64
	RepoName           string
	Mode               string
	TriggerSource      string
	PRNumber           int
	HeadRef            string
	HeadSHA            string
	BaseRef            string
	BaseSHA            string
	ChangedPaths       []string
	RiskTier           string
	PolicyOverride     *PolicyOverride
	RepoExecution      *agentcfg.ReviewExecution
	TriggerMode        string
	FastChecks         []string
	DebounceSeconds    int
	MaxConcurrency     int
	BindTimeoutSeconds int
	TimeoutSeconds     int
	ResultGraceSeconds int
	LostRetries        int
	Priority           int
	RulesCommit        string
	Instructions       string
	AllowedRepos       []string
	PriorFindings      []map[string]any
	RerunOf            int64
}

func normalizeEnqueueInput(in *EnqueueInput) error {
	if in.RepoID <= 0 || in.RepoName == "" || in.HeadSHA == "" {
		return errors.New("repo_id, repo_name, and head_sha are required")
	}
	if in.Mode == "" {
		if in.PRNumber > 0 {
			in.Mode = ModePRDiff
		} else {
			in.Mode = ModeManualSnapshot
		}
	}
	if in.Mode != ModeManualSnapshot && in.BaseSHA == "" {
		return fmt.Errorf("mode %s requires exact base_sha", in.Mode)
	}
	if in.TriggerMode == "" {
		in.TriggerMode = agentcfg.TriggerAfterFastCI
	}
	in.DebounceSeconds = max(in.DebounceSeconds, 0)
	if in.MaxConcurrency <= 0 {
		in.MaxConcurrency = 1
	}
	if in.BindTimeoutSeconds <= 0 {
		in.BindTimeoutSeconds = int(agentcfg.DefaultBindTimeout / time.Second)
	}
	if in.TimeoutSeconds <= 0 {
		in.TimeoutSeconds = int(time.Hour / time.Second)
	}
	if in.ResultGraceSeconds <= 0 {
		in.ResultGraceSeconds = int(agentcfg.DefaultResultGrace / time.Second)
	}
	if in.LostRetries < 0 {
		in.LostRetries = agentcfg.DefaultLostRetries
	}
	if in.Priority <= 0 {
		in.Priority = 1
	}
	return nil
}

func (s *Service) EnqueueTask(ctx context.Context, in EnqueueInput) (int64, error) {
	if err := normalizeEnqueueInput(&in); err != nil {
		return 0, err
	}
	risk := ClassifyRisk(in.ChangedPaths, in.RiskTier)
	policy := MergePolicy(DefaultPolicyForRisk(risk), in.RepoExecution, in.PolicyOverride)
	groupKey := "cloud-review:manual:" + in.HeadSHA
	if in.PRNumber > 0 {
		groupKey = fmt.Sprintf("cloud-review:pr:%d", in.PRNumber)
	}
	rulesDigest := sha256Hex([]byte(in.RulesCommit + "\n" + in.Instructions))
	priorJSON := mustJSON(in.PriorFindings)
	if len(in.PriorFindings) == 0 {
		priorJSON = []byte("[]")
	}
	now := s.now()
	var taskID int64
	var policyBlock string
	if err := ValidatePolicyCombination(s.models, policy); err != nil {
		policyBlock = err.Error()
	}

	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := store.LockXact(ctx, tx, fmt.Sprintf("kiln:ai-cloud-group:%d:%s", in.RepoID, groupKey)); err != nil {
			return err
		}
		dedupeBase := fmt.Sprintf("%d:%s:%d:%s:%s:%s", in.RepoID, in.Mode, in.PRNumber, in.HeadSHA, in.BaseRef, in.BaseSHA)
		var gen int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(dedupe_gen), 0) + 1 FROM ai_cloud_tasks
			WHERE repo_id=$1 AND pr_number=$2 AND head_sha=$3 AND base_ref=$4`,
			in.RepoID, in.PRNumber, in.HeadSHA, in.BaseRef).Scan(&gen); err != nil {
			return err
		}
		if in.PRNumber > 0 && in.RerunOf == 0 && in.Mode != ModeManualSnapshot {
			if err := s.supersedeOtherScopeTx(ctx, tx, in.RepoID, groupKey, in.Mode, in.HeadSHA, in.BaseRef, in.BaseSHA, now, "superseded"); err != nil {
				return err
			}
		}
		dedupeKey := fmt.Sprintf("%s:g%d", dedupeBase, gen)
		switch {
		case in.RerunOf > 0:
			dedupeKey = fmt.Sprintf("%s:rerun:%s", dedupeBase, randtoken.New(8))
		case in.Mode == ModeManualSnapshot:
			dedupeKey = fmt.Sprintf("%s:manual:%s", dedupeBase, randtoken.New(8))
		default:
			var existing int64
			err := tx.QueryRow(ctx, `SELECT id FROM ai_cloud_tasks
				WHERE repo_id=$1 AND mode=$2 AND pr_number=$3 AND head_sha=$4 AND base_ref=$5 AND base_sha=$6
				  AND rerun_of IS NULL AND state IN ('debouncing','waiting_ci','ready','running','blocked','succeeded','failed','timed_out')
				ORDER BY id DESC LIMIT 1`,
				in.RepoID, in.Mode, in.PRNumber, in.HeadSHA, in.BaseRef, in.BaseSHA).Scan(&existing)
			if err == nil {
				taskID = existing
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		devAgents, indErr := s.lookupDevAgents(ctx, tx, in.RepoID, in.PRNumber, in.HeadRef)
		if indErr != nil {
			return indErr
		}
		state := TaskDebouncing
		reason := "debounce_window"
		debounceUntil := now.Add(time.Duration(in.DebounceSeconds) * time.Second)
		switch {
		case policyBlock != "":
			state, reason = TaskBlocked, policyBlock
		case slices.Contains(devAgents, defaultCloudAgent):
			state, reason = TaskBlocked, "independence_blocked: PR was developed by "+defaultCloudAgent
		case slices.Contains(devAgents, "unknown"):
			state, reason = TaskBlocked, "independence_blocked: PR developer agent identity is unknown"
		}
		scopeRef := "scope_" + sha256Hex([]byte(dedupeKey + "\n" + in.HeadSHA + "\n" + in.BaseSHA))[:24]
		policyRef := "pol_" + sha256Hex(mustJSON(policy))[:24]
		var rerunOf *int64
		if in.RerunOf > 0 {
			rerunOf = &in.RerunOf
		}
		if err := tx.QueryRow(ctx, `INSERT INTO ai_cloud_tasks (
				repo_id, repo_name, mode, trigger_source, pr_number, head_ref, head_sha, base_ref, base_sha,
				dedupe_key, dedupe_gen, group_key, rerun_of, trigger_mode, fast_checks, debounce_seconds, debounce_until,
				max_concurrency, bind_timeout_seconds, timeout_seconds, result_grace_seconds, lost_retries,
				priority, risk_tier, requested_policy, scope_ref, policy_ref, rules_commit, rules_digest, instructions,
				allowed_repos, prior_findings, dev_agents, state, state_reason, created_at, updated_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,
				$10,$11,$12,$13,$14,$15,$16,$17,
				$18,$19,$20,$21,$22,
				$23,$24,$25,$26,$27,$28,$29,$30,
				$31,$32,$33,$34,$35,$36,$36
			) RETURNING id`,
			in.RepoID, in.RepoName, in.Mode, in.TriggerSource, in.PRNumber, in.HeadRef, in.HeadSHA, in.BaseRef, in.BaseSHA,
			dedupeKey, gen, groupKey, rerunOf, in.TriggerMode, nonNilSlice(in.FastChecks), in.DebounceSeconds, &debounceUntil,
			in.MaxConcurrency, in.BindTimeoutSeconds, in.TimeoutSeconds, in.ResultGraceSeconds, in.LostRetries,
			in.Priority, risk, mustJSON(policy), scopeRef, policyRef, in.RulesCommit, rulesDigest, in.Instructions,
			nonNilSlice(in.AllowedRepos), priorJSON, nonNilSlice(devAgents), state, reason, now,
		).Scan(&taskID); err != nil {
			return err
		}
		if state == TaskDebouncing && in.DebounceSeconds == 0 {
			return s.evaluateTaskTx(ctx, tx, taskID, now)
		}
		return nil
	})
	return taskID, err
}

func (s *Service) lookupDevAgents(ctx context.Context, q store.Querier, repoID int64, pr int, headRef string) ([]string, error) {
	if pr == 0 {
		return nil, nil
	}
	b, _ := devreport.ParseWorkItemBranch(headRef)
	rows, err := q.Query(ctx, `SELECT dev_agents FROM dev_work_items
		WHERE repo_id=$1 AND (pr_number=$2 OR design_pr=$2 OR id=$3)
		ORDER BY (pr_number=$2 OR design_pr=$2) IS TRUE DESC, id DESC LIMIT 1`, repoID, pr, b.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var agents []string
	if err := rows.Scan(&agents); err != nil {
		return nil, err
	}
	return agents, rows.Err()
}

func (s *Service) supersedeOtherScopeTx(ctx context.Context, tx pgx.Tx, repoID int64, groupKey, mode, headSHA, baseRef, baseSHA string, now time.Time, reason string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM ai_cloud_tasks
		WHERE repo_id=$1 AND group_key=$2
		  AND state IN ('debouncing','waiting_ci','ready','running')
		  AND NOT (mode=$3 AND head_sha=$4 AND base_ref=$5 AND base_sha=$6)
		ORDER BY id FOR UPDATE`, repoID, groupKey, mode, headSHA, baseRef, baseSHA)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.cancelTaskTx(ctx, tx, id, reason, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) supersedeGroupTx(ctx context.Context, tx pgx.Tx, repoID int64, groupKey string, now time.Time, reason string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM ai_cloud_tasks
		WHERE repo_id=$1 AND group_key=$2 AND state IN ('debouncing','waiting_ci','ready','running')
		ORDER BY id FOR UPDATE`, repoID, groupKey)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.cancelTaskTx(ctx, tx, id, reason, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) CancelPR(ctx context.Context, repoID int64, pr int, reason string) error {
	if pr == 0 {
		return nil
	}
	groupKey := fmt.Sprintf("cloud-review:pr:%d", pr)
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := store.LockXact(ctx, tx, fmt.Sprintf("kiln:ai-cloud-group:%d:%s", repoID, groupKey)); err != nil {
			return err
		}
		return s.supersedeGroupTx(ctx, tx, repoID, groupKey, s.now(), reason)
	})
}

func (s *Service) CancelTask(ctx context.Context, taskID int64, reason string) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		return s.cancelTaskTx(ctx, tx, taskID, reason, s.now())
	})
}

func (s *Service) cancelTaskTx(ctx context.Context, tx pgx.Tx, taskID int64, reason string, now time.Time) error {
	var (
		repoName string
		state    string
		curAtt   *int64
		epoch    int64
	)
	err := tx.QueryRow(ctx, `SELECT repo_name, state, current_attempt_id, epoch FROM ai_cloud_tasks WHERE id=$1 FOR UPDATE`, taskID).
		Scan(&repoName, &state, &curAtt, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("cloud task not found")
	}
	if err != nil {
		return err
	}
	if state == TaskSucceeded || state == TaskFailed || state == TaskTimedOut || state == TaskCancelled {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state='cancelled', state_reason=$2, cancel_requested=true, cancel_reason=$2, finished_at=$3, updated_at=$3
		WHERE id=$1`, taskID, reason, now); err != nil {
		return err
	}
	if curAtt != nil {
		if err := s.cancelAttemptTx(ctx, tx, repoName, *curAtt, reason, now); err != nil {
			return err
		}
	}
	if state == TaskRunning {
		if err := s.notifyIfNextReadyTx(ctx, tx, now); err != nil {
			return err
		}
	}
	_ = epoch
	return nil
}

func (s *Service) cancelAttemptTx(ctx context.Context, tx pgx.Tx, repoName string, attemptID int64, reason string, now time.Time) error {
	var (
		phase     string
		sessionID *string
		attEpoch  int64
	)
	err := tx.QueryRow(ctx, `SELECT phase, session_id, epoch FROM ai_cloud_attempts WHERE id=$1 FOR UPDATE`, attemptID).
		Scan(&phase, &sessionID, &attEpoch)
	if err != nil {
		return err
	}
	if phase != PhaseStarting && phase != PhaseRunning {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_attempts
		SET phase='cancelled', launch_granted=false, failure_stage='cancelled', failure_code=$2, finished_at=$3
		WHERE id=$1`, attemptID, reason, now); err != nil {
		return err
	}
	sid := ""
	if sessionID != nil {
		sid = *sessionID
	}
	return s.enqueueCancelledTx(ctx, tx, repoName, attemptID, attEpoch, sid, reason, now)
}

const evalBatchSize = 100

func (s *Service) EvaluatePending(ctx context.Context) error {
	now := s.now()
	visited := make([]int64, 0, evalBatchSize)
	for ctx.Err() == nil {
		rows, err := s.db.Query(ctx, `SELECT id FROM ai_cloud_tasks
			WHERE state IN ('debouncing','waiting_ci')
			  AND (debounce_until IS NULL OR debounce_until <= $1)
			  AND NOT (id = ANY($2))
			ORDER BY (state = 'debouncing') DESC, updated_at ASC, id ASC
			LIMIT $3`, now, visited, evalBatchSize)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			visited = append(visited, id)
			if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
				return s.evaluateTaskTx(ctx, tx, id, now)
			}); err != nil {
				s.log.Warn("cloudreview evaluate task failed", "task", id, "err", err)
			}
		}
		if len(ids) < evalBatchSize {
			return nil
		}
	}
	return nil
}

func (s *Service) evaluateTaskTx(ctx context.Context, tx pgx.Tx, taskID int64, now time.Time) error {
	var (
		repoID        int64
		repoName      string
		prNumber      int
		headSHA       string
		baseRef       string
		state         string
		triggerMode   string
		fastChecks    []string
		debounceUntil *time.Time
		readyGen      int
	)
	err := tx.QueryRow(ctx, `SELECT repo_id, repo_name, pr_number, head_sha, base_ref, state, trigger_mode, fast_checks, debounce_until, ready_gen
		FROM ai_cloud_tasks WHERE id=$1 FOR UPDATE`, taskID).
		Scan(&repoID, &repoName, &prNumber, &headSHA, &baseRef, &state, &triggerMode, &fastChecks, &debounceUntil, &readyGen)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if state != TaskDebouncing && state != TaskWaitingCI {
		return nil
	}
	if debounceUntil != nil && debounceUntil.After(now) {
		return nil
	}
	var snap *CISnapshot
	if s.ci != nil {
		snap, err = s.ci.Snapshot(ctx, repoID, prNumber, headSHA, baseRef)
		if err != nil {
			return err
		}
	}
	snapJSON := mustJSON(snap)
	if snap == nil {
		snapJSON = []byte("{}")
	}
	switch triggerMode {
	case agentcfg.TriggerParallel:
		return s.markTaskReadyTx(ctx, tx, taskID, repoName, readyGen+1, snapJSON, "parallel_ready", now)
	case agentcfg.TriggerAfterFastCI:
		if len(fastChecks) == 0 {
			_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='waiting_ci', state_reason='missing_fast_checks', ci_snapshot=$2, updated_at=$3 WHERE id=$1`,
				taskID, snapJSON, now)
			return err
		}
		ok, reason := checksAllSucceeded(snap, fastChecks, false)
		if !ok {
			_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='waiting_ci', state_reason=$2, ci_snapshot=$3, updated_at=$4 WHERE id=$1`,
				taskID, reason, snapJSON, now)
			return err
		}
		return s.markTaskReadyTx(ctx, tx, taskID, repoName, readyGen+1, snapJSON, "fast_ci_passed", now)
	case agentcfg.TriggerAfterFullCI:
		if snap == nil {
			_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='waiting_ci', state_reason='ci_snapshot_unavailable', updated_at=$2 WHERE id=$1`,
				taskID, now)
			return err
		}
		req := make([]string, 0, len(snap.Required))
		for _, r := range snap.Required {
			if r == "ai-review" || strings.HasPrefix(r, "ai-review/") {
				continue
			}
			req = append(req, r)
		}
		if len(req) == 0 {
			_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='waiting_ci', state_reason='missing_required_ci', ci_snapshot=$2, updated_at=$3 WHERE id=$1`,
				taskID, snapJSON, now)
			return err
		}
		ok, reason := checksAllSucceeded(snap, req, true)
		if !ok {
			_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='waiting_ci', state_reason=$2, ci_snapshot=$3, updated_at=$4 WHERE id=$1`,
				taskID, reason, snapJSON, now)
			return err
		}
		return s.markTaskReadyTx(ctx, tx, taskID, repoName, readyGen+1, snapJSON, "full_ci_passed", now)
	default:
		_, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks SET state='blocked', state_reason=$2, updated_at=$3 WHERE id=$1`,
			taskID, "unsupported_trigger_mode:"+triggerMode, now)
		return err
	}
}

func checksAllSucceeded(snap *CISnapshot, required []string, ignoreSelf bool) (bool, string) {
	if snap == nil {
		return false, "waiting_ci:no_snapshot"
	}
	byName := make(map[string]string, len(snap.Checks))
	for _, c := range snap.Checks {
		if ignoreSelf && (c.Name == "ai-review" || strings.HasPrefix(c.Name, "ai-review/")) {
			continue
		}
		byName[c.Name] = c.State
	}
	var waiting, failed []string
	for _, req := range required {
		st, exists := byName[req]
		if !exists {
			waiting = append(waiting, req+":missing")
			continue
		}
		switch st {
		case "succeeded", "success":
		case "failed", "failure", "timed_out", "cancelled", "skipped":
			failed = append(failed, req+":"+st)
		default:
			waiting = append(waiting, req+":"+st)
		}
	}
	if len(failed) > 0 {
		return false, "ci_check_blocked:" + strings.Join(failed, ",")
	}
	if len(waiting) > 0 {
		return false, "ci_check_pending:" + strings.Join(waiting, ",")
	}
	return true, ""
}

func (s *Service) markTaskReadyTx(ctx context.Context, tx pgx.Tx, taskID int64, repoName string, readyGen int, snapJSON []byte, reason string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE ai_cloud_tasks
		SET state='ready', state_reason=$2, ready_gen=$3, ready_at=$4, last_notified_at=$4, ci_snapshot=$5, updated_at=$4
		WHERE id=$1`, taskID, reason, readyGen, now, snapJSON); err != nil {
		return err
	}
	return s.enqueueReadyTx(ctx, tx, repoName, now)
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
