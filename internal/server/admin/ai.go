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

func (s *Service) requireAI() (*ai.Service, error) {
	if s.ai == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("未启用 AI 审计服务"))
	}
	return s.ai, nil
}

func (a *rpcAPI) ListAIReviews(ctx context.Context, req *connect.Request[apiv1.ListAIReviewsRequest]) (*connect.Response[apiv1.ListAIReviewsResponse], error) {
	svc, err := a.s.requireAI()
	if err != nil {
		return nil, err
	}
	var repoID int64
	if req.Msg.Repo != "" {
		repo, err := store.FindRepo(ctx, a.s.db, req.Msg.Repo)
		if err != nil {
			return nil, notFound("找不到仓库 %s", req.Msg.Repo)
		}
		repoID = repo.ID
	}
	runs, err := svc.ListRuns(ctx, ai.ListFilter{
		RepoID: repoID,
		State:  req.Msg.State,
		Limit:  int(req.Msg.Limit),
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
	svc, err := a.s.requireAI()
	if err != nil {
		return nil, err
	}
	r, err := svc.GetRun(ctx, req.Msg.Id)
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", req.Msg.Id)
	}
	if err != nil {
		return nil, err
	}
	attempts, err := svc.ListAttempts(ctx, r.ID)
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
	svc, err := a.s.requireAI()
	if err != nil {
		return nil, err
	}
	repo, err := store.FindRepo(ctx, a.s.db, req.Msg.Repo)
	if err != nil {
		return nil, notFound("找不到仓库 %s", req.Msg.Repo)
	}
	actor := rpcActor(ctx)
	r, err := svc.TriggerManual(ctx, ai.ManualRequest{
		Repo:     repo,
		PRNumber: int(req.Msg.PrNumber),
		Ref:      req.Msg.Ref,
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
	if err := store.Audit(ctx, a.s.db, actor, "ai.review.trigger", map[string]any{"ai_run_id": r.ID, "repo": repo.FullName(), "pr": req.Msg.PrNumber, "ref": req.Msg.Ref}); err != nil {
		a.s.log.Warn("记录审计日志失败", "err", err)
	}
	return connect.NewResponse(&apiv1.TriggerAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func (a *rpcAPI) RerunAIReview(ctx context.Context, req *connect.Request[apiv1.RerunAIReviewRequest]) (*connect.Response[apiv1.RerunAIReviewResponse], error) {
	svc, err := a.s.requireAI()
	if err != nil {
		return nil, err
	}
	actor := rpcActor(ctx)
	r, err := svc.Rerun(ctx, ai.RerunRequest{RunID: req.Msg.Id, Actor: actor})
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", req.Msg.Id)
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
	if err := store.Audit(ctx, a.s.db, actor, "ai.review.rerun", map[string]any{"orig_id": req.Msg.Id, "ai_run_id": r.ID}); err != nil {
		a.s.log.Warn("记录审计日志失败", "err", err)
	}
	return connect.NewResponse(&apiv1.RerunAIReviewResponse{Run: toProtoAIReview(r)}), nil
}

func (a *rpcAPI) CancelAIReview(ctx context.Context, req *connect.Request[apiv1.CancelAIReviewRequest]) (*connect.Response[apiv1.CancelAIReviewResponse], error) {
	svc, err := a.s.requireAI()
	if err != nil {
		return nil, err
	}
	actor := rpcActor(ctx)
	r, err := svc.CancelRun(ctx, req.Msg.Id, actor, req.Msg.Reason)
	if errors.Is(err, ai.ErrNotFound) {
		return nil, notFound("找不到 AI 审计 #%d", req.Msg.Id)
	}
	if errors.Is(err, ai.ErrInvalidStat) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		return nil, err
	}
	if err := store.Audit(ctx, a.s.db, actor, "ai.review.cancel", map[string]any{"ai_run_id": r.ID, "reason": req.Msg.Reason}); err != nil {
		a.s.log.Warn("记录审计日志失败", "err", err)
	}
	return connect.NewResponse(&apiv1.CancelAIReviewResponse{Run: toProtoAIReview(r)}), nil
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
