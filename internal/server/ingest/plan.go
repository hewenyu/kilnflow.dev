package ingest

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

type planned struct {
	runs    int
	reviews int
}

func (p planned) total() int { return p.runs + p.reviews }

func (p planned) String() string {
	if p.reviews > 0 {
		return fmt.Sprintf("新建 %d 个 run，%d 个 AI 审计", p.runs, p.reviews)
	}
	return fmt.Sprintf("新建 %d 个 run", p.runs)
}

func (i *Ingester) planEvent(ctx context.Context, ev *planner.Request) (planned, error) {
	ids, err := i.planner.PlanEvent(ctx, ev)
	n := planned{runs: len(ids)}
	if ev.Event != workflow.EventPullRequest || err != nil {
		return n, err
	}
	reviews, rerr := i.planAIReview(ctx, ev)
	if rerr != nil {
		return n, rerr
	}
	n.reviews = reviews
	return n, i.markPRPlanned(ctx, ev)
}

func (i *Ingester) planAIReview(ctx context.Context, ev *planner.Request) (int, error) {
	if i.reviews == nil || ev.PRNumber <= 0 {
		return 0, nil
	}
	if ev.Draft {
		return 0, i.reviews.CancelPullRequest(ctx, ev.Repo.ID, ev.PRNumber, "PR 为草稿")
	}
	run, err := i.reviews.PlanPullRequest(ctx, ai.PullRequestEvent{
		Repo:      ev.Repo,
		PRNumber:  ev.PRNumber,
		HeadRef:   ev.HeadRef,
		HeadSHA:   ev.SHA,
		BaseRef:   ev.BaseRef,
		BaseSHA:   ev.BaseSHA,
		Sender:    ev.SenderLogin,
		Source:    "webhook",
		FromSelf:  ev.FromSelf,
		CIPlanned: true,
	})
	if err != nil || run == nil {
		return 0, err
	}
	return 1, nil
}

// markPRPlanned 记录 PR 的 head 已经按目标分支规划完成（pr_plans，合并队列据此判断，PLAN #28.3、#30.3）。
// 只增不改：乱序到达的旧 head 事件不会影响新 head 的记录。写入失败时事件稍后重试（按去重键不会重复规划）。
// 新记下时同一事务中记为自动入队的候选（PLAN #29.5）：验证可能在规划完成之前就已经结束并提名过，当时执行者看到规划没有
// 完成会丢掉候选，重试的规划不再新建、也就不会再提名。目标分支是否允许自动合并由执行者按 .kiln/merge.yml 裁决
// （PLAN #28.5），这里不按分支过滤。
func (i *Ingester) markPRPlanned(ctx context.Context, ev *planner.Request) error {
	if ev.PRNumber == 0 {
		return nil
	}
	nominated := false
	err := i.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			ev.Repo.ID, ev.PRNumber, ev.SHA, ev.BaseRef)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		nominated = true
		return mqevents.NominateAutoMerge(ctx, i.outbox, tx, ev.Repo.ID, ev.PRNumber)
	})
	if err != nil {
		return fmt.Errorf("记录 PR #%d 的规划：%w", ev.PRNumber, err)
	}
	if nominated {
		i.hub.KickOutbox()
	}
	return nil
}
