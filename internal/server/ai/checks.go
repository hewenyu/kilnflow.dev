package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/checkrun"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

const externalIDPrefix = "ai-review:"

type checkRunPayload struct {
	RunID int64 `json:"run_id"`
}

func ExternalID(runID int64) string {
	return fmt.Sprintf("%s%d", externalIDPrefix, runID)
}

func ParseExternalID(ext string) (runID int64, ok bool) {
	raw, found := strings.CutPrefix(ext, externalIDPrefix)
	if !found {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (s *Service) enqueueCheckRun(ctx context.Context, q store.Execer, runID int64) error {
	return s.outbox.Enqueue(ctx, q, fmt.Sprintf("ai-check:%d", runID), KindCheckRun, checkRunPayload{RunID: runID})
}

func (s *Service) HandleCheckRunOutbox(ctx context.Context, payload []byte) error {
	if s.gh == nil {
		return nil
	}
	var p checkRunPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("解析 ai.check_run payload：%w", err)
	}
	run, err := s.GetRun(ctx, p.RunID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	repo, err := store.GetRepo(ctx, s.db, run.RepoID)
	if err != nil {
		return err
	}
	cr := &gh.CheckRun{
		Name:       CheckName,
		HeadSHA:    run.HeadSHA,
		ExternalID: ExternalID(run.ID),
		DetailsURL: s.reviewDetailURL(run.ID),
		Output: &gh.CheckRunOutput{
			Title:   checkRunTitle(run),
			Summary: shorten.Text(checkRunSummary(run), checkrun.MaxSummaryBytes),
		},
	}
	if run.StartedAt != nil {
		cr.StartedAt = run.StartedAt
	}
	switch run.State {
	case StateDebouncing, StateWaitingCI, StateReady:
		cr.Status = gh.CheckStatusQueued
	case StateRunning:
		if run.StartedAt == nil {
			cr.Status = gh.CheckStatusQueued
		} else {
			cr.Status = gh.CheckStatusInProgress
		}
	case StateSucceeded:
		checkrun.SetCompleted(cr, "success", run.FinishedAt)
	case StateFailed:
		checkrun.SetCompleted(cr, "failure", run.FinishedAt)
	case StateCancelled:
		checkrun.SetCompleted(cr, "cancelled", run.FinishedAt)
	case StateSkipped:
		checkrun.SetCompleted(cr, "skipped", run.FinishedAt)
	default:
		checkrun.SetCompleted(cr, "failure", run.FinishedAt)
	}
	target := checkrun.Target{
		Inst:  s.gh.Inst(repo.InstallationID),
		Repo:  repo.FullName(),
		SHA:   run.HeadSHA,
		AppID: s.cfg.AppID,
	}
	return checkrun.Upsert(ctx, target, cr, run.CheckRunID, func(id int64) error {
		_, err := s.db.Exec(ctx, `UPDATE ai_review_runs SET check_run_id=$2, updated_at=$3 WHERE id=$1`, run.ID, id, s.now())
		return err
	})
}

func (s *Service) reviewDetailURL(runID int64) string {
	base := strings.TrimRight(s.cfg.PublicURL, "/")
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/ai/reviews/%d", base, runID)
}

func checkRunTitle(run *Run) string {
	switch run.State {
	case StateDebouncing:
		return "AI 审计防抖等待中"
	case StateWaitingCI:
		return "AI 审计等待前置 CI"
	case StateReady:
		return "AI 审计等待云端领取"
	case StateRunning:
		if run.StartedAt == nil {
			return "AI 审计已分配，等待云端会话绑定"
		}
		return fmt.Sprintf("AI 审计执行中（%s）", run.Provider)
	case StateSucceeded:
		return "AI 审计通过（无阻塞问题）"
	case StateFailed:
		if run.ConfigError != "" {
			return "AI 审计配置错误"
		}
		if run.Verdict == "issues_found" {
			return "AI 审计发现问题"
		}
		return "AI 审计失败"
	case StateCancelled:
		return "AI 审计已取消"
	case StateSkipped:
		return "AI 审计已跳过"
	default:
		return "AI 审计"
	}
}

func checkRunSummary(run *Run) string {
	if run.ConfigError != "" {
		return "配置错误：" + run.ConfigError
	}
	if run.SummaryMarkdown != "" {
		return run.SummaryMarkdown
	}
	if run.StateReason != "" {
		return run.StateReason
	}
	return fmt.Sprintf("驱动：`%s`；状态：`%s`", run.Provider, run.State)
}

func scanRun(row pgx.Row) (*Run, error) {
	var r Run
	err := row.Scan(
		&r.ID, &r.RepoID, &r.RepoName, &r.Provider, &r.Model, &r.TriggerSource, &r.Sender,
		&r.PRNumber, &r.HeadRef, &r.HeadSHA, &r.BaseRef, &r.BaseSHA, &r.FamilyID, &r.GroupKey, &r.RerunOf,
		&r.TriggerMode, &r.FastChecks, &r.DebounceSeconds, &r.DebounceUntil, &r.MaxConcurrency,
		&r.BindTimeoutSeconds, &r.TimeoutSeconds, &r.LostRetries, &r.RulesCommit, &r.RulesDigest,
		&r.ConfigError, &r.State, &r.StateReason,
		&r.Epoch, &r.AttemptCount, &r.LostCount, &r.CurrentAttemptID, &r.CheckRunID, &r.Verdict,
		&r.ReviewURL, &r.ReviewState, &r.CreatedAt, &r.ReadyAt, &r.StartedAt,
		&r.FinishedAt, &r.PurgedAt, &r.UpdatedAt,
		&r.Instructions, &r.AllowedRepos, &r.ReportJSON, &r.SummaryMarkdown,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

const runMetadataCols = `id, repo_id, repo_name, provider, model, trigger_source, sender,
	pr_number, head_ref, head_sha, base_ref, base_sha, coalesce(family_id, id), group_key, rerun_of,
	trigger_mode, fast_checks, debounce_seconds, debounce_until, max_concurrency,
	bind_timeout_seconds, timeout_seconds, lost_retries, rules_commit, rules_digest,
	config_error, state, state_reason,
	epoch, attempt_count, lost_count, current_attempt_id, check_run_id, verdict,
	review_url, review_state, created_at, ready_at, started_at,
	finished_at, purged_at, updated_at`

const runSelectCols = runMetadataCols + `, instructions, allowed_repos, report, summary_markdown`
