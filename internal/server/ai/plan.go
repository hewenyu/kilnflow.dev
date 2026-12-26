package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type PullRequestEvent struct {
	Repo      *store.Repo
	PRNumber  int
	HeadRef   string
	HeadSHA   string
	BaseRef   string
	BaseSHA   string
	Sender    string
	Source    string
	Draft     bool
	FromSelf  bool
	CIPlanned bool
}

type RerunRequest struct {
	RunID      int64
	Actor      string
	DeliveryID string
}

type ManualRequest struct {
	Repo     *store.Repo
	PRNumber int
	Ref      string
	Actor    string
}

func (s *Service) PlanPullRequest(ctx context.Context, ev PullRequestEvent) (*Run, error) {
	if ev.Repo == nil || ev.PRNumber <= 0 || ev.HeadSHA == "" {
		return nil, ErrInvalidArg
	}
	groupKey := s.GroupKeyForPR(ev.PRNumber)
	if ev.Draft {
		if err := s.supersedeGroup(ctx, ev.Repo.ID, groupKey, 0, "PR 为草稿"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	cfgDedupe := fmt.Sprintf("pr-cfg:%d:%d:%s:%s:%s", ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef, ev.BaseSHA)

	headRaw, headFound, err := s.readRepoFile(ctx, ev.Repo, ev.HeadSHA, agentcfg.Path)
	if err != nil {
		return nil, fmt.Errorf("读取 PR 配置 %s：%w", agentcfg.Path, err)
	}
	if !headFound {
		if err := s.supersedeGroup(ctx, ev.Repo.ID, groupKey, 0, "PR 已移除 AI 审计配置"); err != nil {
			return nil, err
		}
		return nil, nil
	}

	headCfg, parseErr := agentcfg.Parse(headRaw)
	if parseErr != nil {
		return s.createFailedConfigRun(ctx, ev, cfgDedupe, groupKey, agentcfg.DefaultProvider, "", parseErr.Error())
	}
	if !headCfg.Review.IsEnabled() {
		if err := s.supersedeGroup(ctx, ev.Repo.ID, groupKey, 0, "PR 已关闭 AI 审计"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if s.driver(headCfg.Review.Provider) == nil {
		msg := fmt.Sprintf("未注册的云端审计驱动 %q", headCfg.Review.Provider)
		return s.createFailedConfigRun(ctx, ev, cfgDedupe, groupKey, headCfg.Review.Provider, headCfg.Review.Model, msg)
	}

	instRaw, allowedRepos, failRun, err := s.resolveBaseRules(ctx, ev, cfgDedupe, groupKey, headCfg)
	if err != nil || failRun != nil {
		return failRun, err
	}
	sum := sha256.Sum256(instRaw)
	rulesDigest := "sha256:" + hex.EncodeToString(sum[:])
	dedupeKey := fmt.Sprintf("pr:%d:%d:%s:%s:%s", ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef, rulesDigest)

	now := s.now()
	debounceSec := headCfg.Review.Trigger.Debounce()
	var (
		created *Run
		isNew   bool
	)
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var txErr error
		created, isNew, txErr = s.planPullRequestTx(ctx, tx, ev, dedupeKey, groupKey, headCfg, rulesDigest, string(instRaw), allowedRepos, now, debounceSec)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	if isNew {
		s.hub.KickOutbox()
	}
	return created, nil
}

func (s *Service) planPullRequestTx(
	ctx context.Context,
	tx pgx.Tx,
	ev PullRequestEvent,
	dedupeKey, groupKey string,
	headCfg *agentcfg.Config,
	rulesDigest, instructions string,
	allowedRepos []string,
	now time.Time,
	debounceSec int,
) (*Run, bool, error) {
	if err := store.LockXact(ctx, tx, groupLockKey(ev.Repo.ID, groupKey)); err != nil {
		return nil, false, err
	}
	existing, err := replayPlanTx(ctx, tx, dedupeKey, allowedRepos)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	if ev.FromSelf && s.updatedFrom != nil {
		carried, err := s.tryCarryOverTx(ctx, tx, ev, dedupeKey, groupKey, headCfg, rulesDigest, instructions, allowedRepos, now)
		if err != nil {
			return nil, false, err
		}
		if carried != nil {
			return carried, true, nil
		}
	}
	initState, debounceUntil, readyAt, finishedAt, reason, err := s.initialReviewState(ctx, tx, ev, headCfg, now, debounceSec)
	if err != nil {
		return nil, false, err
	}
	if err := s.supersedeGroupTx(ctx, tx, ev.Repo.ID, groupKey, 0, "已被新的提交取代"); err != nil {
		return nil, false, err
	}
	created, err := scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
		repo_id, repo_name, provider, model, trigger_source, sender,
		pr_number, head_ref, head_sha, base_ref, base_sha, dedupe_key, group_key,
		trigger_mode, fast_checks, debounce_seconds, debounce_until, max_concurrency,
		bind_timeout_seconds, timeout_seconds, lost_retries,
		rules_commit, rules_digest, instructions, allowed_repos,
		state, state_reason, ready_at, finished_at, updated_at
	) VALUES (
		$1,$2,$3,$4,$5,$6,
		$7,$8,$9,$10,$11,$12,$13,
		$14,$15,$16,$17,$18,
		$19,$20,$21,
		$22,$23,$24,$25,
		$26,$27,$28,$29,$30
	) RETURNING `+runSelectCols,
		ev.Repo.ID, ev.Repo.FullName(), headCfg.Review.Provider, headCfg.Review.Model, ev.Source, ev.Sender,
		ev.PRNumber, ev.HeadRef, ev.HeadSHA, ev.BaseRef, ev.BaseSHA, dedupeKey, groupKey,
		headCfg.Review.Trigger.Mode, headCfg.Review.Trigger.FastChecks, debounceSec, debounceUntil, headCfg.Review.Concurrency(),
		headCfg.Review.BindTimeout(), headCfg.Review.Timeout()*60, headCfg.Review.Retries(),
		ev.BaseSHA, rulesDigest, instructions, allowedRepos,
		initState, reason, readyAt, finishedAt, now,
	))
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET family_id=id WHERE id=$1`, created.ID); err != nil {
		return nil, false, err
	}
	created.FamilyID = created.ID
	if err := s.enqueueCheckRun(ctx, tx, created.ID); err != nil {
		return nil, false, err
	}
	if initState == StateCancelled {
		if err := s.outbox.PRVerified(ctx, tx, ev.Repo.ID, ev.PRNumber, false); err != nil {
			return nil, false, err
		}
	}
	if created.State == StateReady {
		if err := s.notifyReadyTx(ctx, tx, created.signal("")); err != nil {
			return nil, false, err
		}
	}
	return created, true, nil
}

// 去重键在首条记录上，实际生效的是这个 PR 最近一次规划或重跑的结果。
func replayPlanTx(ctx context.Context, tx pgx.Tx, dedupeKey string, allowedRepos []string) (*Run, error) {
	var firstID, repoID int64
	var pr int
	err := tx.QueryRow(ctx, `SELECT id, repo_id, pr_number FROM ai_review_runs WHERE dedupe_key=$1`, dedupeKey).
		Scan(&firstID, &repoID, &pr)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	latest, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+latestPRRun+` FOR UPDATE`, repoID, pr))
	if err != nil {
		return nil, err
	}
	if latest.FamilyID == firstID && latest.State != StateCancelled && slices.Equal(latest.AllowedRepos, allowedRepos) {
		return latest, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET dedupe_key=NULL WHERE id=$1`, firstID); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *Service) tryCarryOverTx(
	ctx context.Context,
	tx pgx.Tx,
	ev PullRequestEvent,
	dedupeKey, groupKey string,
	headCfg *agentcfg.Config,
	rulesDigest, instructions string,
	allowedRepos []string,
	now time.Time,
) (*Run, error) {
	prevHead, err := s.updatedFrom(ctx, tx, ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef)
	if err != nil || prevHead == "" {
		return nil, err
	}
	prev, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs
		WHERE repo_id=$1 AND pr_number=$2 AND head_sha=$3 AND base_ref=$4 AND pr_number > 0
		ORDER BY id DESC LIMIT 1`, ev.Repo.ID, ev.PRNumber, prevHead, ev.BaseRef))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if prev.State != StateSucceeded || prev.RulesDigest != rulesDigest || !slices.Equal(prev.AllowedRepos, allowedRepos) {
		return nil, nil
	}
	if err := s.supersedeGroupTx(ctx, tx, ev.Repo.ID, groupKey, 0, "已被新的提交取代"); err != nil {
		return nil, err
	}
	reviewState := ReviewPending
	reviewURL := ""
	if prev.ReviewState == ReviewPublished && prev.ReviewURL != "" {
		reviewState = ReviewPublished
		reviewURL = prev.ReviewURL
	}
	created, err := scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
		repo_id, repo_name, provider, model, trigger_source, sender,
		pr_number, head_ref, head_sha, base_ref, base_sha, dedupe_key, group_key,
		trigger_mode, fast_checks, debounce_seconds, max_concurrency,
		bind_timeout_seconds, timeout_seconds, lost_retries,
		rules_commit, rules_digest, instructions, allowed_repos,
		state, state_reason, verdict, report, summary_markdown, review_url, review_state,
		finished_at, updated_at
	) VALUES (
		$1,$2,$3,$4,$5,$6,
		$7,$8,$9,$10,$11,$12,$13,
		$14,$15,0,$16,
		$17,$18,$19,
		$20,$21,$22,$23,
		'succeeded','沿用合并队列更新分支前的 AI 审计结果',$24,$25,$26,$27,$28,
		$29,$29
	) RETURNING `+runSelectCols,
		ev.Repo.ID, ev.Repo.FullName(), headCfg.Review.Provider, headCfg.Review.Model, ev.Source, ev.Sender,
		ev.PRNumber, ev.HeadRef, ev.HeadSHA, ev.BaseRef, ev.BaseSHA, dedupeKey, groupKey,
		headCfg.Review.Trigger.Mode, headCfg.Review.Trigger.FastChecks, headCfg.Review.Concurrency(),
		headCfg.Review.BindTimeout(), headCfg.Review.Timeout()*60, headCfg.Review.Retries(),
		ev.BaseSHA, rulesDigest, instructions, allowedRepos,
		prev.Verdict, nullableJSON(prev.ReportJSON), prev.SummaryMarkdown, reviewURL, reviewState,
		now,
	))
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET family_id=id WHERE id=$1`, created.ID); err != nil {
		return nil, err
	}
	created.FamilyID = created.ID
	if err := s.enqueueCheckRun(ctx, tx, created.ID); err != nil {
		return nil, err
	}
	if err := s.outbox.PRVerified(ctx, tx, ev.Repo.ID, ev.PRNumber, true); err != nil {
		return nil, err
	}
	return created, nil
}

func (s *Service) createFailedConfigRun(ctx context.Context, ev PullRequestEvent, dedupeKey, groupKey, provider, model, cfgErr string) (*Run, error) {
	now := s.now()
	var (
		created *Run
		isNew   bool
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := store.LockXact(ctx, tx, groupLockKey(ev.Repo.ID, groupKey)); err != nil {
			return err
		}
		existing, err := replayPlanTx(ctx, tx, dedupeKey, nil)
		if err != nil {
			return err
		}
		if existing != nil {
			created = existing
			return nil
		}
		if err := s.supersedeGroupTx(ctx, tx, ev.Repo.ID, groupKey, 0, "已被新的提交取代"); err != nil {
			return err
		}
		created, err = scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
			repo_id, repo_name, provider, model, trigger_source, sender,
			pr_number, head_ref, head_sha, base_ref, base_sha, dedupe_key, group_key,
			config_error, state, state_reason, finished_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$17)
		RETURNING `+runSelectCols,
			ev.Repo.ID, ev.Repo.FullName(), provider, model, ev.Source, ev.Sender,
			ev.PRNumber, ev.HeadRef, ev.HeadSHA, ev.BaseRef, ev.BaseSHA, dedupeKey, groupKey,
			cfgErr, StateFailed, cfgErr, now,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET family_id=id WHERE id=$1`, created.ID); err != nil {
			return err
		}
		created.FamilyID = created.ID
		if err := s.enqueueCheckRun(ctx, tx, created.ID); err != nil {
			return err
		}
		isNew = true
		return s.outbox.PRVerified(ctx, tx, ev.Repo.ID, ev.PRNumber, false)
	})
	if err != nil {
		return nil, err
	}
	if isNew {
		s.hub.KickOutbox()
	}
	return created, nil
}

func (s *Service) TriggerManual(ctx context.Context, req ManualRequest) (*Run, error) {
	if req.Repo == nil {
		return nil, ErrInvalidArg
	}
	req.Ref = strings.TrimSpace(req.Ref)
	if req.PRNumber < 0 || (req.PRNumber == 0 && req.Ref == "") || (req.PRNumber > 0 && req.Ref != "") {
		return nil, fmt.Errorf("%w：请指定 PR 编号或 ref，二者只能选一个", ErrInvalidArg)
	}
	if s.gh == nil {
		return nil, errors.New("未配置 GitHub App")
	}
	if req.PRNumber > 0 {
		pr, err := s.gh.Inst(req.Repo.InstallationID).GetPull(ctx, req.Repo.FullName(), req.PRNumber)
		if err != nil {
			return nil, err
		}
		if gh.IsFork(pr.Head, pr.Base) {
			return nil, fmt.Errorf("%w：不支持审计 fork PR", ErrInvalidArg)
		}
		return s.PlanPullRequest(ctx, PullRequestEvent{
			Repo:     req.Repo,
			PRNumber: pr.Number,
			HeadRef:  pr.Head.Ref,
			HeadSHA:  pr.Head.SHA,
			BaseRef:  pr.Base.Ref,
			BaseSHA:  pr.Base.SHA,
			Sender:   req.Actor,
			Source:   "manual",
			Draft:    pr.Draft,
		})
	}
	fullRef, sha, err := gitread.ResolveRef(ctx, s.gh.Inst(req.Repo.InstallationID), req.Repo, req.Ref)
	if err != nil {
		return nil, err
	}
	cfgRaw, found, err := s.readRepoFile(ctx, req.Repo, sha, agentcfg.Path)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w：提交 %s 中不存在 %s", ErrInvalidArg, sha, agentcfg.Path)
	}
	cfg, err := agentcfg.Parse(cfgRaw)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrInvalidArg, err)
	}
	if s.driver(cfg.Review.Provider) == nil {
		return nil, fmt.Errorf("%w：未注册的云端审计驱动 %q", ErrInvalidArg, cfg.Review.Provider)
	}
	instRaw, instFound, err := s.readRepoFile(ctx, req.Repo, sha, cfg.Review.Instructions)
	if err != nil {
		return nil, err
	}
	if !instFound {
		return nil, fmt.Errorf("%w：提交 %s 中不存在 %s", ErrInvalidArg, sha, cfg.Review.Instructions)
	}
	sum := sha256.Sum256(instRaw)
	allowed := cfg.Review.AllowedRepositories
	if len(allowed) == 0 {
		allowed = []string{strings.ToLower(req.Repo.FullName())}
	}
	now := s.now()
	var created *Run
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		created, err = scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
			repo_id, repo_name, provider, model, trigger_source, sender,
			head_ref, head_sha, base_ref, base_sha,
			trigger_mode, fast_checks, debounce_seconds, max_concurrency,
			bind_timeout_seconds, timeout_seconds, lost_retries,
			rules_commit, rules_digest, instructions, allowed_repos,
			state, ready_at, updated_at
		) VALUES (
			$1,$2,$3,$4,'manual',$5,
			$6,$7,$6,$7,
			'parallel','{}',0,$8,
			$9,$10,$11,
			$7,$12,$13,$14,
			$15,$16,$16
		) RETURNING `+runSelectCols,
			req.Repo.ID, req.Repo.FullName(), cfg.Review.Provider, cfg.Review.Model, req.Actor,
			fullRef, sha, cfg.Review.Concurrency(),
			cfg.Review.BindTimeout(), cfg.Review.Timeout()*60, cfg.Review.Retries(),
			"sha256:"+hex.EncodeToString(sum[:]), string(instRaw), allowed,
			StateReady, now,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET family_id=id WHERE id=$1`, created.ID); err != nil {
			return err
		}
		created.FamilyID = created.ID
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

func (s *Service) resolveBaseRules(ctx context.Context, ev PullRequestEvent, dedupeKey, groupKey string, headCfg *agentcfg.Config) ([]byte, []string, *Run, error) {
	if ev.BaseSHA == "" {
		run, err := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, headCfg.Review.Provider, headCfg.Review.Model, "缺少目标分支 base_sha，无法读取可信审计规则")
		return nil, nil, run, err
	}
	instPath := agentcfg.DefaultInstructionsPath
	var allowedRepos []string
	baseRaw, baseFound, err := s.readRepoFile(ctx, ev.Repo, ev.BaseSHA, agentcfg.Path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("读取目标分支配置 %s：%w", agentcfg.Path, err)
	}
	if baseFound {
		baseCfg, err := agentcfg.Parse(baseRaw)
		if err != nil {
			run, createErr := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, headCfg.Review.Provider, headCfg.Review.Model, "目标分支配置无效："+err.Error())
			return nil, nil, run, createErr
		}
		instPath = baseCfg.Review.Instructions
		allowedRepos = baseCfg.Review.AllowedRepositories
	}
	instRaw, instFound, err := s.readRepoFile(ctx, ev.Repo, ev.BaseSHA, instPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("读取目标分支审计说明 %s：%w", instPath, err)
	}
	if !instFound {
		msg := fmt.Sprintf("目标分支 %s 缺少审计说明文件 %s", ev.BaseSHA, instPath)
		run, createErr := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, headCfg.Review.Provider, headCfg.Review.Model, msg)
		return nil, nil, run, createErr
	}
	if len(allowedRepos) == 0 {
		allowedRepos = []string{strings.ToLower(ev.Repo.FullName())}
	}
	return instRaw, allowedRepos, nil, nil
}

func (s *Service) initialReviewState(ctx context.Context, q store.Querier, ev PullRequestEvent, headCfg *agentcfg.Config, now time.Time, debounceSec int) (string, *time.Time, *time.Time, *time.Time, string, error) {
	if debounceSec > 0 {
		t := now.Add(time.Duration(debounceSec) * time.Second)
		return StateDebouncing, &t, nil, nil, "", nil
	}
	gate, err := s.evaluateCIGate(ctx, q, ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef, headCfg.Review.Trigger.Mode, headCfg.Review.Trigger.FastChecks, ev.CIPlanned)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	switch gate {
	case ciGateWaiting:
		return StateWaitingCI, nil, nil, nil, "", nil
	case ciGateFailed:
		return StateCancelled, nil, nil, &now, "前置 CI 未通过", nil
	default:
		return StateReady, nil, &now, nil, "", nil
	}
}
