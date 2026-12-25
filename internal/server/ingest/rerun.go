package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cicheck"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// GitHub 上的 Re-run：check_run.rerequested 和 check_suite.rerequested。

func (i *Ingester) handleCheckRunRerequest(ctx context.Context, delivery string, repo *store.Repo, payload []byte, sender string) (string, error) {
	var p struct {
		CheckRun struct {
			ExternalID string `json:"external_id"`
		} `json:"check_run"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return dropEvent("payload 无法解析，忽略：" + err.Error())
	}
	return i.handleRerequest(ctx, delivery, repo, p.CheckRun.ExternalID, sender)
}

// handleCheckSuiteRerequest 处理 Check Suite 上的 "Re-run all checks"：重跑该 commit 上已结束的 run（按 ID 顺序）。
// 中途被限流时整个事件稍后重试；已经由本 delivery 重跑过的 run 由 planner 按 delivery 去重，不会再次重跑，
// 即使那次重跑在冷却期间已经结束、run 又回到了终态。
func (i *Ingester) handleCheckSuiteRerequest(ctx context.Context, delivery string, repo *store.Repo, payload []byte, sender string) (string, error) {
	var p struct {
		CheckSuite struct {
			HeadSHA string `json:"head_sha"`
		} `json:"check_suite"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return dropEvent("payload 无法解析，忽略：" + err.Error())
	}
	ids, err := store.QueryIDs(ctx, i.db, `SELECT id FROM runs WHERE repo_id=$1 AND sha=$2 AND state NOT IN ('active','queued','skipped') ORDER BY id`,
		repo.ID, p.CheckSuite.HeadSHA)
	if err != nil {
		return "", err
	}
	var failed []string
	var n planned
	for _, id := range ids {
		req := planner.RerunRequest{RunID: id, Mode: store.RerunFailed, Actor: githubActor(sender), DeliveryID: delivery}
		if _, err := i.planner.Rerun(ctx, req); err != nil {
			// 限流时整个事件稍后重试，已经处理过的 run 按 delivery 跳过
			if _, ok := gh.RateLimited(err); ok {
				return "", err
			}
			i.log.Warn("重跑", "run", id, "err", err)
			failed = append(failed, fmt.Sprintf("run #%d：%v", id, err))
			continue
		}
		n.runs++
	}
	if i.reviews != nil {
		aiIDs, err := i.reviews.TerminalRunsOnSHA(ctx, repo.ID, p.CheckSuite.HeadSHA)
		if err != nil {
			return "", err
		}
		for _, id := range aiIDs {
			if _, err := i.reviews.Rerun(ctx, ai.RerunRequest{RunID: id, Actor: githubActor(sender), DeliveryID: delivery}); err != nil {
				if _, ok := gh.RateLimited(err); ok {
					return "", err
				}
				i.log.Warn("重跑 AI 审计", "run", id, "err", err)
				failed = append(failed, fmt.Sprintf("AI 审计 #%d：%v", id, err))
				continue
			}
			n.reviews++
		}
	}
	result := fmt.Sprintf("重跑 %d 个 run", n.runs)
	if n.reviews > 0 {
		result += fmt.Sprintf("，%d 个 AI 审计", n.reviews)
	}
	if len(failed) > 0 {
		result += "，重跑失败：" + strings.Join(failed, "；")
	}
	return result, nil
}

// rerunFailed 处理重跑失败：GitHub 限流时返回错误，等恢复后重试事件；其他原因（例如 run 还没有结束）只记录，不重试。
func rerunFailed(err error) (string, error) {
	if _, ok := gh.RateLimited(err); ok {
		return "", err
	}
	return dropEvent("重跑失败：" + err.Error())
}

// handleRerequest 处理 Check Run 上的 "Re-run"：job 的 Check Run 重跑这个 job，run 的汇总 Check Run 重跑失败的 job。
// external_id 指向的 run 必须属于事件的仓库 repo，否则丢弃（不让一个仓库的事件重跑另一个仓库的 run）。
// 重跑本身失败（例如 run 还没有结束）时只记录原因，不重试事件；事件重试时按 delivery 去重，不会重复重跑。
func (i *Ingester) handleRerequest(ctx context.Context, delivery string, repo *store.Repo, externalID, sender string) (string, error) {
	if aiRunID, ok := ai.ParseExternalID(externalID); ok && i.reviews != nil {
		orig, err := i.reviews.GetRun(ctx, aiRunID)
		if errors.Is(err, ai.ErrNotFound) || (err == nil && orig.RepoID != repo.ID) {
			return dropEvent("找不到 AI 审计记录")
		}
		if err != nil {
			return "", err
		}
		next, err := i.reviews.Rerun(ctx, ai.RerunRequest{RunID: aiRunID, Actor: githubActor(sender), DeliveryID: delivery})
		if err != nil {
			return rerunFailed(err)
		}
		return fmt.Sprintf("重跑 AI 审计 #%d（新建 #%d）", aiRunID, next.ID), nil
	}
	target, err := cicheck.ParseExternalID(externalID)
	if errors.Is(err, cicheck.ErrUnknownExternalID) {
		return "", nil
	}
	if err != nil {
		return dropEvent("external_id 无效：" + externalID)
	}
	actor := githubActor(sender)
	if target.JobID == 0 {
		var ok bool
		if err := i.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id=$1 AND repo_id=$2)`, target.RunID, repo.ID).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return dropEvent("找不到 run")
		}
		r, err := i.planner.Rerun(ctx, planner.RerunRequest{RunID: target.RunID, Mode: store.RerunFailed, Actor: actor, DeliveryID: delivery})
		if err != nil {
			return rerunFailed(err)
		}
		return fmt.Sprintf("重跑 run #%d 失败的 job（rerun %d）", target.RunID, r), nil
	}
	var runID int64
	err = i.db.QueryRow(ctx, `SELECT j.run_id FROM jobs j JOIN runs r ON r.id=j.run_id WHERE j.id=$1 AND r.repo_id=$2`,
		target.JobID, repo.ID).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return dropEvent("找不到 job")
	}
	if err != nil {
		return "", err
	}
	r, err := i.planner.Rerun(ctx, planner.RerunRequest{RunID: runID, Mode: store.RerunJob, JobID: target.JobID, Actor: actor, DeliveryID: delivery})
	if err != nil {
		return rerunFailed(err)
	}
	return fmt.Sprintf("重跑 run #%d 的 job #%d（rerun %d）", runID, target.JobID, r), nil
}
