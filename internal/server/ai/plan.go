package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/repodir"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type PullRequestEvent struct {
	Repo       *store.Repo
	PRNumber   int
	HeadRepoID int64
	HeadRef    string
	HeadSHA    string
	BaseRef    string
	BaseSHA    string
	Sender     string
	Source     string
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

type ciGateResult int

const (
	ciGateReady ciGateResult = iota
	ciGateWaiting
	ciGateFailed
)

func (s *Service) PlanPullRequest(ctx context.Context, ev PullRequestEvent) (*Run, error) {
	if ev.Repo == nil || ev.PRNumber <= 0 || ev.HeadRepoID <= 0 || ev.HeadSHA == "" {
		return nil, ErrInvalidArg
	}
	groupKey := fmt.Sprintf("review:pr:%d", ev.PRNumber)
	dedupeKey := fmt.Sprintf("pr:%d:%d:%s:%s", ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseSHA)
	configSHA := ev.HeadSHA
	if ev.HeadRepoID != ev.Repo.ID {
		if ev.BaseSHA == "" {
			return nil, ErrInvalidArg
		}
		dedupeKey = fmt.Sprintf("fork:%d:%s", ev.HeadRepoID, dedupeKey)
		configSHA = ev.BaseSHA
		ev.HeadRef = gitref.PullHead(ev.PRNumber)
	}

	if existing, err := s.getByDedupeKey(ctx, dedupeKey); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	raw, found, err := s.readRepoFile(ctx, ev.Repo, configSHA, agentcfg.Path)
	if err != nil {
		return nil, fmt.Errorf("读取 PR 配置 %s：%w", agentcfg.Path, err)
	}
	if !found {
		if err := s.supersedeGroup(ctx, ev.Repo.ID, groupKey, 0, "缺少 AI 审计配置"); err != nil {
			return nil, err
		}
		return nil, nil
	}

	cfg, parseErr := agentcfg.Parse(raw)
	if parseErr != nil {
		return s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, agentcfg.DefaultProvider, "", parseErr.Error())
	}
	if !cfg.Review.IsEnabled() {
		if err := s.supersedeGroup(ctx, ev.Repo.ID, groupKey, 0, "PR 已关闭 AI 审计"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if s.driver(cfg.Review.Provider) == nil {
		msg := fmt.Sprintf("未注册的云端审计驱动 %q", cfg.Review.Provider)
		return s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, cfg.Review.Provider, cfg.Review.Model, msg)
	}

	instRaw, allowedRepos, failRun, err := s.resolveBaseRules(ctx, ev, dedupeKey, groupKey, cfg)
	if err != nil || failRun != nil {
		return failRun, err
	}
	rulesDigest := instructionsDigest(instRaw)

	now := s.now()
	debounceSec := cfg.Review.Trigger.Debounce()
	initState, debounceUntil, readyAt, finishedAt, reason, err := s.initialReviewState(ctx, ev, cfg, now, debounceSec)
	if err != nil {
		return nil, err
	}

	var (
		created   *Run
		cancelled []RunSignal
	)
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		cancelled, err = s.supersedeGroupTx(ctx, tx, ev.Repo.ID, groupKey, 0, "已被新的提交取代")
		if err != nil {
			return err
		}
		created, err = scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
			repo_id, repo_name, provider, model, trigger_source, sender,
			pr_number, head_ref, head_sha, base_ref, base_sha, dedupe_key, group_key,
			trigger_mode, fast_checks, debounce_seconds, debounce_until, max_concurrency,
			bind_timeout_seconds, timeout_seconds, lost_retries,
			rules_commit, rules_digest, instructions, allowed_repos,
			state, state_reason, ready_at, finished_at, updated_at, head_repo_id
		) VALUES (
			$1,$2,$3,$4,$5,$6,
			$7,$8,$9,$10,$11,$12,$13,
			$14,$15,$16,$17,$18,
			$19,$20,$21,
			$22,$23,$24,$25,
			$26,$27,$28,$29,$30,$31
		) ON CONFLICT (dedupe_key) DO NOTHING
		RETURNING `+runSelectCols,
			ev.Repo.ID, ev.Repo.FullName(), cfg.Review.Provider, cfg.Review.Model, ev.Source, ev.Sender,
			ev.PRNumber, ev.HeadRef, ev.HeadSHA, ev.BaseRef, ev.BaseSHA, dedupeKey, groupKey,
			cfg.Review.Trigger.Mode, cfg.Review.Trigger.FastChecks, debounceSec, debounceUntil, cfg.Review.Concurrency(),
			cfg.Review.BindTimeout(), cfg.Review.Timeout()*60, cfg.Review.Retries(),
			ev.BaseSHA, rulesDigest, string(instRaw), allowedRepos,
			initState, reason, readyAt, finishedAt, now, ev.HeadRepoID,
		))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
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
		if initState == StateCancelled {
			if err := s.outbox.PRVerified(ctx, tx, ev.Repo.ID, ev.PRNumber, false); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if created == nil {
		return s.getByDedupeKey(ctx, dedupeKey)
	}
	s.hub.All()
	for _, sig := range cancelled {
		s.notifyCancelled(ctx, sig)
	}
	if created.State == StateReady {
		s.notifyReady(ctx, created.signal(""))
	}
	return created, nil
}

func (s *Service) createFailedConfigRun(ctx context.Context, ev PullRequestEvent, dedupeKey, groupKey, provider, model, cfgErr string) (*Run, error) {
	now := s.now()
	var (
		created   *Run
		cancelled []RunSignal
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		cancelled, err = s.supersedeGroupTx(ctx, tx, ev.Repo.ID, groupKey, 0, "已被新的提交取代")
		if err != nil {
			return err
		}
		created, err = scanRun(tx.QueryRow(ctx, `INSERT INTO ai_review_runs (
			repo_id, repo_name, provider, model, trigger_source, sender,
			pr_number, head_ref, head_sha, base_ref, base_sha, dedupe_key, group_key,
			config_error, state, state_reason, finished_at, updated_at, head_repo_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$17,$18)
		ON CONFLICT (dedupe_key) DO NOTHING
		RETURNING `+runSelectCols,
			ev.Repo.ID, ev.Repo.FullName(), provider, model, ev.Source, ev.Sender,
			ev.PRNumber, ev.HeadRef, ev.HeadSHA, ev.BaseRef, ev.BaseSHA, dedupeKey, groupKey,
			cfgErr, StateFailed, cfgErr, now, ev.HeadRepoID,
		))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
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
		return s.outbox.PRVerified(ctx, tx, ev.Repo.ID, ev.PRNumber, false)
	})
	if err != nil {
		return nil, err
	}
	if created == nil {
		return s.getByDedupeKey(ctx, dedupeKey)
	}
	s.hub.All()
	for _, sig := range cancelled {
		s.notifyCancelled(ctx, sig)
	}
	return created, nil
}

func instructionsDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Service) readRulesAt(ctx context.Context, repo *store.Repo, sha string) (*agentcfg.Config, []byte, error) {
	cfgRaw, found, err := s.readRepoFile(ctx, repo, sha, agentcfg.Path)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, fmt.Errorf("提交 %s 中不存在 %s", sha, agentcfg.Path)
	}
	cfg, err := agentcfg.Parse(cfgRaw)
	if err != nil {
		return nil, nil, err
	}
	if s.driver(cfg.Review.Provider) == nil {
		return nil, nil, fmt.Errorf("未注册的云端审计驱动 %q", cfg.Review.Provider)
	}
	instRaw, instFound, err := s.readRepoFile(ctx, repo, sha, cfg.Review.Instructions)
	if err != nil {
		return nil, nil, err
	}
	if !instFound {
		return nil, nil, fmt.Errorf("提交 %s 中不存在 %s", sha, cfg.Review.Instructions)
	}
	return cfg, instRaw, nil
}

func (s *Service) readRepoFile(ctx context.Context, repo *store.Repo, sha, filePath string) ([]byte, bool, error) {
	if s.gh == nil || s.git == nil {
		return nil, false, errors.New("未配置 GitHub App 或 gitread")
	}
	inst := s.gh.Inst(repo.InstallationID)
	tree, err := s.git.Tree(ctx, inst, repo, sha)
	if err != nil {
		return nil, false, err
	}
	blobSHA := gitread.FindBlob(tree, filePath)
	if blobSHA == "" {
		return nil, false, nil
	}
	data, err := s.git.Blob(ctx, inst, repo, blobSHA)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *Service) evaluateCIGate(ctx context.Context, q store.Querier, repoID int64, pr int, headSHA, baseRef, mode string, fastChecks []string) (ciGateResult, error) {
	if mode == agentcfg.TriggerParallel || s.ciVerif == nil || pr <= 0 {
		return ciGateReady, nil
	}
	verifs, err := s.ciVerif(ctx, q, repoID, pr, headSHA, baseRef, mode == agentcfg.TriggerAfterFastCI)
	if err != nil {
		return ciGateWaiting, err
	}
	if len(verifs) == 0 {
		return ciGateWaiting, nil
	}
	if mode == agentcfg.TriggerAfterFullCI {
		for _, v := range verifs {
			if v.Builtin {
				continue
			}
			switch store.RunState(v.State) {
			case store.RunSucceeded, store.RunSkipped:
			case store.RunFailed, store.RunCancelled:
				return ciGateFailed, nil
			default:
				return ciGateWaiting, nil
			}
		}
		return ciGateReady, nil
	}
	status := map[string]string{}
	for _, v := range verifs {
		if v.Builtin {
			continue
		}
		status[v.Source] = v.State
		for _, j := range v.Jobs {
			status[v.Source+"/"+j.Name] = j.State
		}
	}
	for _, req := range fastChecks {
		st, ok := status[req]
		if !ok {
			return ciGateWaiting, nil
		}
		switch store.RunState(st) {
		case store.RunSucceeded, store.RunSkipped:
		case store.RunFailed, store.RunCancelled:
			return ciGateFailed, nil
		default:
			return ciGateWaiting, nil
		}
	}
	return ciGateReady, nil
}

func (s *Service) OnCIVerificationChanged(ctx context.Context, repoID int64, pr int, headSHA string) error {
	if pr <= 0 {
		return nil
	}
	var ids []int64
	if headSHA != "" {
		var err error
		ids, err = store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND head_sha=$3 AND state=$4 ORDER BY id`,
			repoID, pr, headSHA, StateWaitingCI)
		if err != nil {
			return err
		}
	} else {
		var err error
		ids, err = store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND state=$3 ORDER BY id`,
			repoID, pr, StateWaitingCI)
		if err != nil {
			return err
		}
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
	var (
		readySig  *RunSignal
		cancelSig *RunSignal
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1 FOR UPDATE`, runID))
		if errors.Is(err, ErrNotFound) || run.State != StateWaitingCI {
			return nil
		}
		if err != nil {
			return err
		}
		gate, err := s.evaluateCIGate(ctx, tx, run.RepoID, run.PRNumber, run.HeadSHA, run.BaseRef, run.TriggerMode, run.FastChecks)
		if err != nil {
			return err
		}
		switch gate {
		case ciGateReady:
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, ready_at=$3, updated_at=$3 WHERE id=$1`, run.ID, StateReady, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			sig := run.signal("")
			readySig = &sig
		case ciGateFailed:
			reason := "前置 CI 未通过"
			if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4 WHERE id=$1`,
				run.ID, StateCancelled, reason, now); err != nil {
				return err
			}
			if err := s.enqueueCheckRun(ctx, tx, run.ID); err != nil {
				return err
			}
			if err := s.outbox.PRVerified(ctx, tx, run.RepoID, run.PRNumber, false); err != nil {
				return err
			}
			sig := run.signal(reason)
			cancelSig = &sig
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if readySig != nil {
		s.hub.All()
		s.notifyReady(ctx, *readySig)
		return true, nil
	}
	if cancelSig != nil {
		s.hub.All()
		s.notifyCancelled(ctx, *cancelSig)
		return true, nil
	}
	return false, nil
}

func (s *Service) CancelPullRequest(ctx context.Context, repoID int64, pr int, reason string) error {
	if pr <= 0 {
		return nil
	}
	return s.supersedeGroup(ctx, repoID, fmt.Sprintf("review:pr:%d", pr), 0, reason)
}

func (s *Service) CancelRun(ctx context.Context, runID int64, actor, reason string) (*Run, error) {
	if reason == "" {
		reason = "已取消"
	}
	if actor != "" {
		reason = fmt.Sprintf("%s（%s）", reason, actor)
	}
	now := s.now()
	var (
		updated *Run
		sig     *RunSignal
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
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
		updated, err = scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4 WHERE id=$1 RETURNING `+runSelectCols,
			runID, StateCancelled, reason, now))
		if err != nil {
			return err
		}
		if err := s.enqueueCheckRun(ctx, tx, runID); err != nil {
			return err
		}
		if updated.PRNumber > 0 {
			return s.outbox.PRVerified(ctx, tx, updated.RepoID, updated.PRNumber, false)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if updated != nil {
		s.hub.All()
		ss := updated.signal(reason)
		sig = &ss
		s.notifyCancelled(ctx, *sig)
	}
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
	if req.DeliveryID != "" {
		if dup, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE family_id=$1 AND delivery_id=$2`,
			orig.FamilyID, req.DeliveryID)); err == nil {
			return dup, nil
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if orig.PRNumber > 0 && orig.HeadRepoID != orig.RepoID {
		if err := s.checkPullRerun(ctx, orig); err != nil {
			return nil, err
		}
	}
	now := s.now()
	var (
		created   *Run
		cancelled []RunSignal
	)
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		if orig.GroupKey != "" {
			cancelled, err = s.supersedeGroupTx(ctx, tx, orig.RepoID, orig.GroupKey, 0, "已被重跑取代")
			if err != nil {
				return err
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
			state, ready_at, updated_at, head_repo_id
		) VALUES (
			$1,$2,$3,$4,'rerun',$5,
			$6,$7,$8,$9,$10,$11,$12,$13,$14,
			$15,$16,0,$17,
			$18,$19,$20,
			$21,$22,$23,$24,
			$25,$26,$26,$27
		) RETURNING `+runSelectCols,
			orig.RepoID, orig.RepoName, orig.Provider, orig.Model, req.Actor,
			orig.PRNumber, orig.HeadRef, orig.HeadSHA, orig.BaseRef, orig.BaseSHA, orig.FamilyID, delivery, orig.GroupKey, orig.ID,
			orig.TriggerMode, orig.FastChecks, orig.MaxConcurrency,
			orig.BindTimeoutSeconds, orig.TimeoutSeconds, orig.LostRetries,
			orig.RulesCommit, orig.RulesDigest, orig.Instructions, orig.AllowedRepos,
			StateReady, now, orig.HeadRepoID,
		))
		if err != nil {
			return err
		}
		return s.enqueueCheckRun(ctx, tx, created.ID)
	})
	if err != nil {
		return nil, err
	}
	s.hub.All()
	for _, sig := range cancelled {
		s.notifyCancelled(ctx, sig)
	}
	s.notifyReady(ctx, created.signal(""))
	return created, nil
}

func (s *Service) checkPullRerun(ctx context.Context, orig *Run) error {
	repo, err := store.GetRepo(ctx, s.db, orig.RepoID)
	if err != nil {
		return err
	}
	pr, err := repodir.PullForChecks(ctx, s.gh, repo, orig.PRNumber)
	if err != nil {
		return err
	}
	if orig.HeadRepoID == 0 && !gh.IsFork(pr.Head, pr.Base) {
		orig.HeadRepoID = repo.ID
		return nil
	}
	if orig.HeadRepoID != pr.Head.Repo.ID || pr.Head.SHA != orig.HeadSHA || pr.Base.Ref != orig.BaseRef || pr.Base.SHA != orig.BaseSHA {
		return errors.New("fork PR 的来源、head 或目标分支已改变，请按当前 PR 发起审计")
	}
	if orig.ConfigError != "" || orig.RulesCommit != orig.BaseSHA ||
		len(orig.AllowedRepos) != 1 || !strings.EqualFold(orig.AllowedRepos[0], repo.FullName()) {
		return errors.New("无法复用 fork PR 的审计规则，请检查目标分支配置后发起新审计")
	}
	if orig.PurgedAt != nil {
		_, rules, err := s.readRulesAt(ctx, repo, orig.BaseSHA)
		if err != nil {
			return err
		}
		if instructionsDigest(rules) != orig.RulesDigest {
			return errors.New("重新读取的目标分支审计说明与原摘要不符")
		}
		orig.Instructions = string(rules)
	}
	return nil
}

func (s *Service) TriggerManual(ctx context.Context, req ManualRequest) (*Run, error) {
	if req.Repo == nil {
		return nil, ErrInvalidArg
	}
	if req.PRNumber > 0 {
		pr, err := repodir.PullForChecks(ctx, s.gh, req.Repo, req.PRNumber)
		if err != nil {
			return nil, err
		}
		run, err := s.PlanPullRequest(ctx, PullRequestEvent{
			Repo:       req.Repo,
			PRNumber:   pr.Number,
			HeadRepoID: pr.Head.Repo.ID,
			HeadRef:    pr.Head.Ref,
			HeadSHA:    pr.Head.SHA,
			BaseRef:    pr.Base.Ref,
			BaseSHA:    pr.Base.SHA,
			Sender:     req.Actor,
			Source:     "manual",
		})
		if err == nil && run == nil {
			return nil, errors.New("仓库未启用 PR 的 AI 审计")
		}
		return run, err
	}
	if s.gh == nil {
		return nil, errors.New("未配置 GitHub App")
	}
	fullRef, sha, err := gitread.ResolveRef(ctx, s.gh.Inst(req.Repo.InstallationID), req.Repo, req.Ref)
	if err != nil {
		return nil, err
	}
	cfg, instRaw, err := s.readRulesAt(ctx, req.Repo, sha)
	if err != nil {
		return nil, err
	}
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
			instructionsDigest(instRaw), string(instRaw), allowed,
			StateReady, now,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET family_id=id WHERE id=$1`, created.ID); err != nil {
			return err
		}
		created.FamilyID = created.ID
		return s.enqueueCheckRun(ctx, tx, created.ID)
	})
	if err != nil {
		return nil, err
	}
	s.hub.All()
	s.notifyReady(ctx, created.signal(""))
	return created, nil
}

func (s *Service) supersedeGroup(ctx context.Context, repoID int64, groupKey string, keepID int64, reason string) error {
	var cancelled []RunSignal
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		cancelled, err = s.supersedeGroupTx(ctx, tx, repoID, groupKey, keepID, reason)
		return err
	})
	if err != nil {
		return err
	}
	if len(cancelled) > 0 {
		s.hub.All()
		for _, sig := range cancelled {
			s.notifyCancelled(ctx, sig)
		}
	}
	return nil
}

func (s *Service) supersedeGroupTx(ctx context.Context, tx pgx.Tx, repoID int64, groupKey string, keepID int64, reason string) ([]RunSignal, error) {
	if groupKey == "" {
		return nil, nil
	}
	now := s.now()
	rows, err := tx.Query(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs
		WHERE repo_id=$1 AND group_key=$2 AND id<>$3 AND state IN ('debouncing','waiting_ci','ready','running')
		FOR UPDATE`, repoID, groupKey, keepID)
	if err != nil {
		return nil, err
	}
	var open []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sigs := make([]RunSignal, 0, len(open))
	for _, r := range open {
		if r.CurrentAttemptID != nil {
			if _, err := tx.Exec(ctx, `UPDATE ai_review_attempts SET phase=$2, outcome_reason=$3, finished_at=$4 WHERE id=$1 AND phase IN ($5,$6)`,
				*r.CurrentAttemptID, PhaseCancelled, reason, now, PhaseStarting, PhaseRunning); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_review_runs SET state=$2, state_reason=$3, finished_at=$4, updated_at=$4 WHERE id=$1`,
			r.ID, StateCancelled, reason, now); err != nil {
			return nil, err
		}
		if err := s.enqueueCheckRun(ctx, tx, r.ID); err != nil {
			return nil, err
		}
		sigs = append(sigs, r.signal(reason))
	}
	return sigs, nil
}

func (s *Service) getByDedupeKey(ctx context.Context, key string) (*Run, error) {
	return scanRun(s.db.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE dedupe_key=$1`, key))
}

func (s *Service) GetRun(ctx context.Context, id int64) (*Run, error) {
	return scanRun(s.db.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1`, id))
}

func (s *Service) ListAttempts(ctx context.Context, runID int64) ([]*Attempt, error) {
	rows, err := s.db.Query(ctx, `SELECT id, run_id, number, epoch, idempotency_key, environment_id,
		session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
		outcome_reason, verdict, report, raw_output, started_at, finished_at
		FROM ai_review_attempts WHERE run_id=$1 ORDER BY id DESC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Attempt
	for rows.Next() {
		var a Attempt
		if err := rows.Scan(&a.ID, &a.RunID, &a.Number, &a.Epoch, &a.IdempotencyKey, &a.EnvironmentID,
			&a.SessionID, &a.SessionURL, &a.TaskBrief, &a.Phase, &a.BindDeadline, &a.BoundAt, &a.ExecutionDeadline,
			&a.OutcomeReason, &a.Verdict, &a.ReportJSON, &a.RawOutput, &a.StartedAt, &a.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

type ListFilter struct {
	RepoID int64
	State  string
	Limit  int
}

func (s *Service) ListRuns(ctx context.Context, f ListFilter) ([]*Run, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		clauses []string
		args    []any
	)
	if f.RepoID > 0 {
		args = append(args, f.RepoID)
		clauses = append(clauses, fmt.Sprintf("repo_id=$%d", len(args)))
	}
	switch f.State {
	case "", "all":
	case "active":
		clauses = append(clauses, "state IN ('debouncing','waiting_ci','ready','running')")
	default:
		args = append(args, f.State)
		clauses = append(clauses, fmt.Sprintf("state=$%d", len(args)))
	}
	args = append(args, limit)
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}
	rows, err := s.db.Query(ctx, fmt.Sprintf(`SELECT %s FROM ai_review_runs %s ORDER BY id DESC LIMIT $%d`, runSelectCols, where, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) TerminalRunsOnSHA(ctx context.Context, repoID int64, sha string) ([]int64, error) {
	return store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs
		WHERE repo_id=$1 AND head_sha=$2 AND state IN ('succeeded','failed','cancelled')
		ORDER BY id`, repoID, sha)
}

func (s *Service) GroupKeyForPR(pr int) string {
	return fmt.Sprintf("review:pr:%d", pr)
}

func (s *Service) CheckRunName() string { return CheckName }

func (s *Service) RegisterOutbox(handle func(kind string, h func(context.Context, []byte) error)) {
	handle(KindCheckRun, s.HandleCheckRunOutbox)
	handle(KindPRReview, s.HandlePRReviewOutbox)
}

func (s *Service) resolveBaseRules(ctx context.Context, ev PullRequestEvent, dedupeKey, groupKey string, cfg *agentcfg.Config) ([]byte, []string, *Run, error) {
	if ev.BaseSHA == "" {
		run, err := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, cfg.Review.Provider, cfg.Review.Model, "缺少目标分支 base_sha，无法读取可信审计规则")
		return nil, nil, run, err
	}
	instPath := cfg.Review.Instructions
	var allowedRepos []string
	if ev.HeadRepoID == ev.Repo.ID {
		instPath = agentcfg.DefaultInstructionsPath
		baseRaw, baseFound, err := s.readRepoFile(ctx, ev.Repo, ev.BaseSHA, agentcfg.Path)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("读取目标分支配置 %s：%w", agentcfg.Path, err)
		}
		if baseFound {
			baseCfg, err := agentcfg.Parse(baseRaw)
			if err != nil {
				run, createErr := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, cfg.Review.Provider, cfg.Review.Model, "目标分支配置无效："+err.Error())
				return nil, nil, run, createErr
			}
			instPath = baseCfg.Review.Instructions
			allowedRepos = baseCfg.Review.AllowedRepositories
		}
	}
	instRaw, instFound, err := s.readRepoFile(ctx, ev.Repo, ev.BaseSHA, instPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("读取目标分支审计说明 %s：%w", instPath, err)
	}
	if !instFound {
		msg := fmt.Sprintf("目标分支 %s 缺少审计说明文件 %s", ev.BaseSHA, instPath)
		run, createErr := s.createFailedConfigRun(ctx, ev, dedupeKey, groupKey, cfg.Review.Provider, cfg.Review.Model, msg)
		return nil, nil, run, createErr
	}
	if len(allowedRepos) == 0 {
		allowedRepos = []string{strings.ToLower(ev.Repo.FullName())}
	}
	return instRaw, allowedRepos, nil, nil
}

func (s *Service) initialReviewState(ctx context.Context, ev PullRequestEvent, cfg *agentcfg.Config, now timeVal, debounceSec int) (string, *timeVal, *timeVal, *timeVal, string, error) {
	if debounceSec > 0 {
		t := now.Add(seconds(debounceSec))
		return StateDebouncing, &t, nil, nil, "", nil
	}
	gate, err := s.evaluateCIGate(ctx, s.db, ev.Repo.ID, ev.PRNumber, ev.HeadSHA, ev.BaseRef, cfg.Review.Trigger.Mode, cfg.Review.Trigger.FastChecks)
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
