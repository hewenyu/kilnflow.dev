package review

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/agentcfg"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai/aispec"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// 重跑（PLAN #30.6）：都建新请求（新的 Check Run），rerun_of 指向被重跑的请求，family_id 指向首次请求，按任务 key 对应。
// 重跑旧 head 不取代当前 head 的审计。GitHub 触发的重跑按 webhook delivery 幂等：同一个 delivery 对同一个请求族至多重跑一次。
// 关联的工作项固定在请求族根：重跑不按当前 PR / 分支重新选择。

// RerunMode 是重跑的方式。
type RerunMode string

const (
	// RerunAll 重新执行全部任务。
	RerunAll RerunMode = "all"
	// RerunFailed 只重新执行没有成功的任务，成功的沿用。
	RerunFailed RerunMode = "failed"
	// RerunTask 只重新执行一个任务，其余沿用（Check Run 上的 Re-run）。
	RerunTask RerunMode = "task"
)

// RerunRequest 是一次重跑。
type RerunRequest struct {
	RequestID int64
	Mode      RerunMode
	// TaskID 是 Mode 为 task 时要重跑的任务（属于 RequestID）。
	TaskID int64
	Actor  string
	Source string
	// DeliveryID 是触发重跑的 webhook delivery（GitHub 上的 Re-run）；Dashboard、CLI 的重跑为空。
	DeliveryID string
}

// ErrNotFinished 表示请求还没有结束，不能重跑。
var ErrNotFinished = errors.New("AI 请求还没有结束，不能重跑")

// Rerun 重跑一个已结束的审计请求，返回新的请求（同一个 delivery 已经重跑过时返回那次的请求）。
func (p *Reviews) Rerun(ctx context.Context, req RerunRequest) (*ai.Request, error) {
	if p.gh == nil {
		return nil, ErrNoGitHubApp
	}
	prev, err := ai.GetRequest(ctx, p.db, req.RequestID, false)
	if err != nil {
		return nil, err
	}
	if prev.Type != agentcfg.TaskReview {
		return nil, ai.ErrNotRerunnable
	}
	// 先于读取 GitHub 和"还没有结束"的检查：同一个 delivery 重试时不把已处理的请求当作失败
	if req.DeliveryID != "" {
		if r, err := ai.RerunByDelivery(ctx, p.db, prev.FamilyID, req.DeliveryID); err != nil || r != nil {
			return r, err
		}
	}
	if !prev.State.Terminal() {
		return nil, fmt.Errorf("AI 审计请求 #%d：%w", prev.ID, ErrNotFinished)
	}
	tasks, err := ai.RequestTasks(ctx, p.db, prev.ID, false)
	if err != nil {
		return nil, err
	}
	if req.Mode == RerunTask && !hasTask(tasks, req.TaskID) {
		return nil, fmt.Errorf("任务 #%d 不属于 AI 审计请求 #%d", req.TaskID, prev.ID)
	}
	ev, err := p.eventOf(ctx, prev, req)
	if err != nil {
		return nil, err
	}
	nr := p.newRequest(ev, "")
	nr.RerunOf, nr.DeliveryID = prev, req.DeliveryID
	inst := p.gh.Inst(ev.Repo.InstallationID)
	tree, err := p.git.Tree(ctx, inst, ev.Repo, prev.SHA)
	if err != nil {
		return nil, fmt.Errorf("读取 git tree：%w", err)
	}
	cfgBlob := gitread.FindBlob(tree, agentcfg.ConfigPath)
	if cfgBlob == "" {
		return nil, fmt.Errorf("commit %s 中没有 %s，无法重跑 AI 审计", prev.SHA, agentcfg.ConfigPath)
	}
	cfg, cfgErr, err := p.readConfig(ctx, inst, ev.Repo, cfgBlob)
	if err != nil {
		return nil, err
	}
	workItem, err := p.familyWorkItem(ctx, prev.FamilyID)
	if err != nil {
		return nil, err
	}
	switch {
	case cfgErr != "":
		nr.ConfigError, nr.Detail = cfgErr, p.detail(ev, workItem, "", nil)
	case !cfg.ReviewEnabled():
		return nil, fmt.Errorf("commit %s 的 %s 关闭了审计，无法重跑 AI 审计", prev.SHA, agentcfg.ConfigPath)
	default:
		tools, toolsErr, err := p.tools(ctx, inst, ev.Repo, tree, cfg)
		if err != nil {
			return nil, err
		}
		if toolsErr != "" {
			nr.ConfigError, nr.Detail = toolsErr, p.detail(ev, workItem, "", nil)
			break
		}
		// 工作项只提供上一轮问题、审计方式等与重跑有关的信息；work_item_id 固定用族根的。
		wi, err := workItemReview(ctx, p.db, ev.Repo.ID, ev.PRNumber, ev.HeadRef)
		if err != nil {
			return nil, err
		}
		b, err := p.build(ctx, inst, ev, tree, cfg, tools, wi, workItem)
		if err != nil {
			return nil, err
		}
		nr.Warnings, nr.Tasks, nr.Detail = b.warnings, b.tasks, p.detail(ev, b.workItem, b.digest, nil)
		nr.Warnings = joinWarnings(nr.Warnings, reuse(nr.Tasks, tasks, req))
	}
	planned, err := p.core.Plan(ctx, nr)
	if err != nil {
		return nil, err
	}
	if planned.Created {
		p.audit(ctx, req.Actor, "ai_request.rerun", map[string]any{
			"ai_request_id": prev.ID, "rerun": planned.Request.ID, "mode": string(req.Mode), "task_id": req.TaskID,
		})
	}
	return planned.Request, nil
}

func hasTask(tasks []*ai.Task, id int64) bool {
	for _, t := range tasks {
		if t.ID == id {
			return true
		}
	}
	return false
}

// reuse 按重跑方式把新任务改为沿用上一次的结果：只重跑失败的沿用成功的任务；重跑单个任务沿用其余的任务（不论结果）。
//
// 沿用还要求任务可以执行的平台相同、审计规则摘要相同：平台或规则变了就必须重新执行，绝不仍写"沿用上一次
// 的结果"。这样的任务返回一条说明（写进请求的 warnings），让重新执行的原因看得见。
func reuse(tasks []ai.NewTask, prev []*ai.Task, req RerunRequest) []string {
	byKey := make(map[string]*ai.Task, len(prev))
	for _, t := range prev {
		byKey[t.Key] = t
	}
	var warnings []string
	for i := range tasks {
		pt, ok := byKey[tasks[i].Key]
		if !ok || !pt.State.Terminal() {
			continue
		}
		switch {
		case req.Mode == RerunFailed && pt.State == ai.TaskSucceeded,
			req.Mode == RerunTask && pt.ID != req.TaskID:
		default:
			continue
		}
		cur, _ := tasks[i].Spec.(*aispec.ReviewSpec)
		var old aispec.ReviewSpec
		switch {
		case cur == nil || pt.DecodeSpec(&old) != nil || old.PolicyDigest == "" || old.PolicyDigest != cur.PolicyDigest:
			warnings = append(warnings, fmt.Sprintf("任务 %s 的审计规则与上一次不同，重新执行（不沿用上一次的结果）", tasks[i].Key))
		case !samePlatforms(pt.Platforms, tasks[i].Platforms):
			warnings = append(warnings, fmt.Sprintf("任务 %s 可以执行的平台与上一次不同，重新执行（不沿用上一次的结果）", tasks[i].Key))
		default:
			tasks[i].ReuseFrom = pt
			tasks[i].ReuseReason = fmt.Sprintf("沿用上一次的结果（任务 #%d）", ai.ReuseSource(pt))
		}
	}
	return warnings
}

// joinWarnings 把说明追加到已有的 warnings（空的部分不留下多余空行）。
func joinWarnings(base string, extra []string) string {
	parts := make([]string, 0, len(extra)+1)
	if strings.TrimSpace(base) != "" {
		parts = append(parts, base)
	}
	for _, w := range extra {
		if strings.TrimSpace(w) != "" {
			parts = append(parts, w)
		}
	}
	return strings.Join(parts, "\n")
}

// eventOf 按被重跑的请求和它的明细还原审计的上下文（PR、分支、base）。
func (p *Reviews) eventOf(ctx context.Context, prev *ai.Request, req RerunRequest) (*Event, error) {
	repo, err := store.GetRepo(ctx, p.db, prev.RepoID)
	if err != nil {
		return nil, err
	}
	ev := &Event{Repo: repo, Event: prev.Event, Ref: prev.Ref, SHA: prev.SHA, Sender: req.Actor, Source: req.Source}
	var pr *int
	err = p.db.QueryRow(ctx, `SELECT pr_number, head_ref, base_ref, base_sha FROM ai_review_requests WHERE request_id=$1`, prev.ID).
		Scan(&pr, &ev.HeadRef, &ev.BaseRef, &ev.BaseSHA)
	if err != nil {
		return nil, fmt.Errorf("读取 AI 审计请求 #%d 的明细：%w", prev.ID, err)
	}
	if pr != nil {
		ev.PRNumber = *pr
	}
	return ev, nil
}

// familyWorkItem 返回请求族根关联的工作项（没有时为 0）。
func (p *Reviews) familyWorkItem(ctx context.Context, familyID int64) (int64, error) {
	var wi *int64
	err := p.db.QueryRow(ctx, `SELECT work_item_id FROM ai_review_requests WHERE request_id=$1`, familyID).Scan(&wi)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("审计请求族根 #%d 没有明细", familyID)
	}
	if err != nil || wi == nil {
		return 0, err
	}
	return *wi, nil
}

// RerunHead 处理 Check Suite 上的 "Re-run all checks"：重跑 commit sha 上已结束的审计（每个请求族最新的一次，只重跑失败的）。
// 返回重跑的请求数。限流时返回错误（事件稍后重试，已经由这个 delivery 重跑过的按 delivery 跳过）。
func (p *Reviews) RerunHead(ctx context.Context, repoID int64, sha, actor, delivery string) (int, error) {
	ids, err := store.QueryIDs(ctx, p.db, `SELECT DISTINCT ON (family_id) id FROM ai_requests
		WHERE type=$1 AND repo_id=$2 AND sha=$3 ORDER BY family_id, id DESC`, agentcfg.TaskReview, repoID, sha)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		r, err := ai.GetRequest(ctx, p.db, id, false)
		if err != nil {
			return n, err
		}
		if !r.State.Terminal() || r.State == ai.RequestSkipped {
			continue
		}
		if _, err := p.Rerun(ctx, RerunRequest{RequestID: id, Mode: RerunFailed, Actor: actor, Source: store.SourceWebhook, DeliveryID: delivery}); err != nil {
			if _, ok := gh.RateLimited(err); ok {
				return n, err
			}
			p.log.Warn("重跑 AI 审计", "request", id, "err", err)
			continue
		}
		n++
	}
	return n, nil
}

// Rerequest 处理 Check Run 上的 "Re-run"：任务的 Check Run 重跑这个任务，请求的 Check Run 重跑没有成功的任务。target 来自
// ai.ResolveExternalID；对象必须属于事件的仓库 repoID，否则返回 found=false（不让一个仓库的事件重跑另一个仓库的审计）。
func (p *Reviews) Rerequest(ctx context.Context, repoID int64, target ai.CheckTarget, actor, delivery string) (r *ai.Request, found bool, err error) {
	req := RerunRequest{RequestID: target.RequestID, Mode: RerunFailed, Actor: actor, Source: store.SourceWebhook, DeliveryID: delivery}
	if target.TaskID != 0 {
		t, err := ai.GetTask(ctx, p.db, target.TaskID, false)
		if errors.Is(err, ai.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		req.RequestID, req.Mode, req.TaskID = t.RequestID, RerunTask, t.ID
	}
	prev, err := ai.GetRequest(ctx, p.db, req.RequestID, false)
	if errors.Is(err, ai.ErrNotFound) || (err == nil && prev.RepoID != repoID) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	r, err = p.Rerun(ctx, req)
	return r, true, err
}
