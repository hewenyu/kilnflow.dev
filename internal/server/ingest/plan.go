package ingest

import (
	"cmp"
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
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

func pullRequest(repo *store.Repo, pr *gh.PullRequest, action, source string) *planner.Request {
	ev := &planner.Request{
		Repo: repo, Event: workflow.EventPullRequest, Ref: workflow.PullRef(pr.Number), SHA: pr.Head.SHA,
		Action: action, PRNumber: pr.Number, BaseRef: pr.Base.Ref, BaseSHA: pr.Base.SHA, HeadRef: pr.Head.Ref,
		SenderLogin: pr.User.Login, SenderIsBot: pr.User.Type == senderTypeBot, Source: source,
	}
	if gh.IsFork(pr.Head, pr.Base) {
		ev.ForkRepoID = pr.Head.Repo.ID
	}
	return ev
}

func (i *Ingester) planEvent(ctx context.Context, ev *planner.Request) (planned, error) {
	ids, err := i.planner.PlanEvent(ctx, ev)
	n := planned{runs: len(ids)}
	if ev.Event != workflow.EventPullRequest || err != nil {
		return n, err
	}
	if i.reviews != nil && ev.PRNumber > 0 {
		run, rerr := i.reviews.PlanPullRequest(ctx, ai.PullRequestEvent{
			Repo:       ev.Repo,
			PRNumber:   ev.PRNumber,
			HeadRef:    ev.HeadRef,
			HeadSHA:    ev.SHA,
			BaseRef:    ev.BaseRef,
			BaseSHA:    ev.BaseSHA,
			Sender:     ev.SenderLogin,
			Source:     ev.Source,
			HeadRepoID: cmp.Or(ev.ForkRepoID, ev.Repo.ID),
		})
		if rerr != nil {
			return n, rerr
		}
		if run != nil {
			n.reviews = 1
		}
	}
	return n, i.markPRPlanned(ctx, ev)
}

func (i *Ingester) markPRPlanned(ctx context.Context, ev *planner.Request) error {
	if ev.PRNumber == 0 {
		return nil
	}
	nominated := false
	err := i.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			ev.Repo.ID, ev.PRNumber, ev.SHA, ev.BaseRef)
		if err != nil || tag.RowsAffected() == 0 || ev.ForkRepoID != 0 {
			return err
		}
		nominated = true
		return mqevents.NominateAutoMerge(ctx, i.outbox, tx, ev.Repo.ID, ev.PRNumber)
	})
	if err != nil {
		return fmt.Errorf("记录 PR #%d 的规划：%w", ev.PRNumber, err)
	}
	if nominated {
		i.hub.All()
	}
	return nil
}
