package admin

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func (s *Service) AIEnabled() bool {
	return s.ai != nil
}

func (s *Service) requireAI() (*ai.Service, error) {
	if s.ai == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("未启用 AI 审计服务"))
	}
	return s.ai, nil
}

func (s *Service) findAIRepo(ctx context.Context, name string) (*store.Repo, error) {
	repo, err := store.FindRepo(ctx, s.db, name)
	if _, badName := errors.AsType[*store.RepoNameError](err); badName || errors.Is(err, store.ErrRepoNotFound) {
		return nil, notFound("找不到仓库 %s", name)
	}
	return repo, err
}

func (s *Service) ListAIReviews(ctx context.Context, repoName string, filter ai.ListFilter) ([]*ai.Run, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, err
	}
	if repoName != "" {
		repo, err := s.findAIRepo(ctx, repoName)
		if err != nil {
			return nil, err
		}
		filter.RepoID = repo.ID
	}
	return svc.ListRuns(ctx, filter)
}

func (s *Service) GetAIReview(ctx context.Context, id int64) (*ai.Run, []*ai.Attempt, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, nil, err
	}
	r, err := svc.GetRun(ctx, id)
	if errors.Is(err, ai.ErrNotFound) {
		return nil, nil, notFound("找不到 AI 审计 #%d", id)
	}
	if err != nil {
		return nil, nil, err
	}
	attempts, err := svc.ListAttempts(ctx, r.ID)
	if err != nil {
		return nil, nil, err
	}
	return r, attempts, nil
}

func (s *Service) TriggerAIReview(ctx context.Context, repoName string, pr int, ref, actor string) (*ai.Run, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, err
	}
	repo, err := s.findAIRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	r, err := svc.TriggerManual(ctx, ai.ManualRequest{
		Repo:     repo,
		PRNumber: pr,
		Ref:      ref,
		Actor:    actor,
	})
	if err != nil {
		if errors.Is(err, ai.ErrInvalidArg) {
			return nil, invalid(err)
		}
		if errors.Is(err, ai.ErrNotFound) {
			return nil, notFound("%s", err.Error())
		}
		return nil, err
	}
	if r == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前 PR 未触发 AI 审计（可能是草稿或未启用配置）"))
	}
	s.auditBestEffort(ctx, actor, "ai.review.trigger", map[string]any{"ai_run_id": r.ID, "repo": repo.FullName(), "pr": pr, "ref": ref})
	return r, nil
}

func (s *Service) CanRerunAIReview(ctx context.Context, run *ai.Run) (bool, error) {
	svc, err := s.requireAI()
	if err != nil {
		return false, err
	}
	err = svc.CheckRerun(ctx, s.db, run)
	if errors.Is(err, ai.ErrInvalidStat) || errors.Is(err, ai.ErrInvalidArg) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) RerunAIReview(ctx context.Context, id int64, actor string) (*ai.Run, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, err
	}
	r, err := svc.Rerun(ctx, ai.RerunRequest{RunID: id, Actor: actor})
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", id)
	}
	if errors.Is(err, ai.ErrInvalidStat) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if errors.Is(err, ai.ErrInvalidArg) {
		return nil, invalid(err)
	}
	if err != nil {
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "ai.review.rerun", map[string]any{"orig_id": id, "ai_run_id": r.ID})
	return r, nil
}

func (s *Service) CancelAIReview(ctx context.Context, id int64, actor, reason string) (*ai.Run, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, err
	}
	r, err := svc.CancelRun(ctx, id, actor, reason)
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", id)
	}
	if errors.Is(err, ai.ErrInvalidStat) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "ai.review.cancel", map[string]any{"ai_run_id": r.ID, "reason": reason})
	return r, nil
}

func (s *Service) ReconcileAIReview(ctx context.Context, id int64, republish bool, actor string) (*ai.Run, error) {
	svc, err := s.requireAI()
	if err != nil {
		return nil, err
	}
	r, err := svc.ReconcileReview(ctx, id, republish)
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", id)
	}
	if errors.Is(err, ai.ErrInvalidStat) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		return nil, err
	}
	action := "recheck"
	if republish {
		action = "republish"
	}
	s.auditBestEffort(ctx, actor, "ai.review.reconcile", map[string]any{"ai_run_id": r.ID, "action": action, "review_state": r.ReviewState})
	return r, nil
}

func (a *rpcAPI) ListAIReviews(ctx context.Context, req *connect.Request[apiv1.ListAIReviewsRequest]) (*connect.Response[apiv1.ListAIReviewsResponse], error) {
	runs, err := a.s.ListAIReviews(ctx, req.Msg.Repo, ai.ListFilter{
		State: req.Msg.State, BeforeID: req.Msg.BeforeId, Limit: int(req.Msg.Limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.AIReviewRun, 0, len(runs))
	for _, r := range runs {
		out = append(out, toProtoAIReview(r))
	}
	return connect.NewResponse(&apiv1.ListAIReviewsResponse{Runs: out}), nil
}

func (a *rpcAPI) GetAIReview(ctx context.Context, req *connect.Request[apiv1.GetAIReviewRequest]) (*connect.Response[apiv1.GetAIReviewResponse], error) {
	r, attempts, err := a.s.GetAIReview(ctx, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	pAttempts := make([]*apiv1.AIReviewAttempt, 0, len(attempts))
	for _, att := range attempts {
		pAttempts = append(pAttempts, toProtoAIAttempt(att))
	}
	return connect.NewResponse(&apiv1.GetAIReviewResponse{
		Run:      toProtoAIReview(r),
		Attempts: pAttempts,
	}), nil
}

func (a *rpcAPI) TriggerAIReview(ctx context.Context, req *connect.Request[apiv1.TriggerAIReviewRequest]) (*connect.Response[apiv1.TriggerAIReviewResponse], error) {
	r, err := a.s.TriggerAIReview(ctx, req.Msg.Repo, int(req.Msg.PrNumber), req.Msg.Ref, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.TriggerAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func (a *rpcAPI) RerunAIReview(ctx context.Context, req *connect.Request[apiv1.RerunAIReviewRequest]) (*connect.Response[apiv1.RerunAIReviewResponse], error) {
	r, err := a.s.RerunAIReview(ctx, req.Msg.Id, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RerunAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func (a *rpcAPI) CancelAIReview(ctx context.Context, req *connect.Request[apiv1.CancelAIReviewRequest]) (*connect.Response[apiv1.CancelAIReviewResponse], error) {
	r, err := a.s.CancelAIReview(ctx, req.Msg.Id, rpcActor(ctx), req.Msg.Reason)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CancelAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func (a *rpcAPI) ReconcileAIReview(ctx context.Context, req *connect.Request[apiv1.ReconcileAIReviewRequest]) (*connect.Response[apiv1.ReconcileAIReviewResponse], error) {
	var republish bool
	switch req.Msg.Action {
	case "", "recheck":
	case "republish":
		republish = true
	default:
		return nil, invalid(errors.New("未知的 action（支持 recheck 或 republish）"))
	}
	r, err := a.s.ReconcileAIReview(ctx, req.Msg.Id, republish, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ReconcileAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func toProtoAIReview(r *ai.Run) *apiv1.AIReviewRun {
	if r == nil {
		return nil
	}
	return &apiv1.AIReviewRun{
		Id:              r.ID,
		Repo:            r.RepoName,
		Provider:        r.Provider,
		Model:           r.Model,
		TriggerSource:   r.TriggerSource,
		Sender:          r.Sender,
		PrNumber:        int32(r.PRNumber), //nolint:gosec // PR 编号远小于 int32 上限
		HeadRef:         r.HeadRef,
		HeadSha:         r.HeadSHA,
		BaseRef:         r.BaseRef,
		BaseSha:         r.BaseSHA,
		RulesCommit:     r.RulesCommit,
		State:           r.State,
		StateReason:     r.StateReason,
		ConfigError:     r.ConfigError,
		Verdict:         r.Verdict,
		SummaryMarkdown: r.SummaryMarkdown,
		ReviewUrl:       r.ReviewURL,
		ReviewState:     r.PRReviewState(),
		Epoch:           r.Epoch,
		AttemptCount:    int32(r.AttemptCount), //nolint:gosec // attempt 数量远小于 int32 上限
		CreatedAt:       r.CreatedAt.Unix(),
		StartedAt:       unixTimePtr(r.StartedAt),
		FinishedAt:      unixTimePtr(r.FinishedAt),
		ReportJson:      string(r.ReportJSON),
	}
}

func toProtoAIAttempt(a *ai.Attempt) *apiv1.AIReviewAttempt {
	return &apiv1.AIReviewAttempt{
		Id:            a.ID,
		Number:        int32(a.Number), //nolint:gosec // attempt 编号远小于 int32 上限
		Epoch:         a.Epoch,
		Phase:         a.Phase,
		SessionId:     a.SessionID,
		SessionUrl:    a.SessionURL,
		OutcomeReason: a.OutcomeReason,
		Verdict:       a.Verdict,
		StartedAt:     a.StartedAt.Unix(),
		FinishedAt:    unixTimePtr(a.FinishedAt),
	}
}

func unixTimePtr(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}
