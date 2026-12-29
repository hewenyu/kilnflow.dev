package main

import (
	"context"
	"fmt"
	"strconv"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

// mergeQueueUsage 是 merge-queue 子命令的用法。
const mergeQueueUsage = "用法：kiln merge-queue list [REPO] | add REPO PR | remove REPO PR | resolve-issues REPO PR [--dismiss]"

// mergeQueueMerged 是合并队列中已合并的项的状态（与 Server 的 merge_queue.state 相同）。
const mergeQueueMerged = "merged"

func toMergeQueueEntryJSON(e *apiv1.MergeQueueEntry) map[string]any {
	if e == nil {
		return nil
	}
	return map[string]any{
		"id":           e.Id,
		"pr":           e.Pr,
		"state":        e.State,
		"head_sha":     e.HeadSha,
		"enqueued_by":  e.EnqueuedBy,
		"status":       e.Status,
		"reason":       e.Reason,
		"merge_sha":    e.MergeSha,
		"enqueued_at":  e.EnqueuedAt,
		"finished_at":  e.FinishedAt,
		"removal":      e.Removal,
		"base_ref":     e.BaseRef,
		"issues_state": e.IssuesState,
	}
}

func toMergeQueueEntriesJSON(list []*apiv1.MergeQueueEntry) []map[string]any {
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		out = append(out, toMergeQueueEntryJSON(e))
	}
	return out
}

// mergeQueue 管理合并队列（PLAN #28）：list、add、remove、resolve-issues。
func (a *app) mergeQueue(ctx context.Context, args []string) error {
	sub, rest := splitSub(args)
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, mergeQueueUsage)
		return nil
	case "list", "add", "remove", "resolve-issues":
	case "":
		return usageErrorf(mergeQueueUsage)
	default:
		return usageErrorf("未知的子命令 merge-queue %s\n%s", sub, mergeQueueUsage)
	}
	fs := newFlags("merge-queue " + sub)
	var dismiss *bool
	if sub == "resolve-issues" {
		dismiss = fs.Bool("dismiss", false, "标记关联 issue 异常已人工处理")
	}
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	var pr int32
	switch {
	case sub == "list" && len(pos) <= 1:
	case (sub == "add" || sub == "remove" || sub == "resolve-issues") && len(pos) == 2:
		// PR 号在协议中是 int32：超出范围的直接拒绝，不截断成另一个 PR
		n, err := strconv.ParseInt(pos[1], 10, 32)
		if err != nil || n <= 0 {
			return usageErrorf("PR 号 %q 无效\n%s", pos[1], mergeQueueUsage)
		}
		pr = int32(n)
	default:
		return usageErrorf(mergeQueueUsage)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	var repo string
	if len(pos) > 0 {
		repo = pos[0]
	}
	switch sub {
	case "add":
		resp, err := cl.AddToMergeQueue(ctx, req(&apiv1.AddToMergeQueueRequest{Repo: repo, Pr: pr}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "repo": repo, "pr": pr, "added": resp.Msg.Added})
		}
		if resp.Msg.Added {
			fmt.Fprintf(a.stdout, "已把 %s#%d 加入合并队列\n", repo, pr)
		} else {
			fmt.Fprintf(a.stdout, "%s#%d 已经在合并队列中\n", repo, pr)
		}
	case "remove":
		if _, err := cl.RemoveFromMergeQueue(ctx, req(&apiv1.RemoveFromMergeQueueRequest{Repo: repo, Pr: pr})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "repo": repo, "pr": pr, "removed": true})
		}
		fmt.Fprintf(a.stdout, "已去掉 %s#%d 的 kiln:merge，合并队列稍后将它移出\n", repo, pr)
	case "resolve-issues":
		action := "retry"
		if dismiss != nil && *dismiss {
			action = "dismiss"
		}
		if _, err := cl.ResolveMergeQueueIssues(ctx, req(&apiv1.ResolveMergeQueueIssuesRequest{Repo: repo, Pr: pr, Action: action})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "repo": repo, "pr": pr, "action": action})
		}
		if action == "dismiss" {
			fmt.Fprintf(a.stdout, "已将 %s#%d 的关联 issue 异常标记为已处理\n", repo, pr)
		} else {
			fmt.Fprintf(a.stdout, "已重新排队处理 %s#%d 的关联 issue\n", repo, pr)
		}
	default:
		return a.mergeQueueList(ctx, cl, repo)
	}
	return nil
}

func (a *app) mergeQueueList(ctx context.Context, cl interface {
	ListMergeQueue(context.Context, *connect.Request[apiv1.ListMergeQueueRequest]) (*connect.Response[apiv1.ListMergeQueueResponse], error)
}, repo string,
) error {
	resp, err := cl.ListMergeQueue(ctx, req(&apiv1.ListMergeQueueRequest{Repo: repo}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		if repo == "" {
			queues := make([]map[string]any, 0, len(resp.Msg.Queues))
			for _, q := range resp.Msg.Queues {
				queues = append(queues, map[string]any{
					"repo":   q.Repo,
					"queued": toMergeQueueEntriesJSON(q.Queued),
					"recent": toMergeQueueEntriesJSON(q.Recent),
				})
			}
			return a.writeJSON(map[string]any{"ok": true, "queues": queues})
		}
		return a.writeJSON(map[string]any{
			"ok":     true,
			"repo":   repo,
			"queued": toMergeQueueEntriesJSON(resp.Msg.Queued),
			"recent": toMergeQueueEntriesJSON(resp.Msg.Recent),
		})
	}
	if repo == "" {
		if len(resp.Msg.Queues) == 0 {
			fmt.Fprintln(a.stdout, "队列为空")
			return nil
		}
		for i, q := range resp.Msg.Queues {
			if i > 0 {
				fmt.Fprintln(a.stdout)
			}
			fmt.Fprintf(a.stdout, "== %s ==\n", q.Repo)
			a.printMergeQueueTables(q.Queued, q.Recent)
		}
		return nil
	}
	a.printMergeQueueTables(resp.Msg.Queued, resp.Msg.Recent)
	return nil
}

func (a *app) printMergeQueueTables(queued, recent []*apiv1.MergeQueueEntry) {
	if len(queued) == 0 {
		fmt.Fprintln(a.stdout, "队列为空")
	} else {
		rows := make([][]string, 0, len(queued))
		// 每条目标分支各自排队（PLAN #28.5）：排位按同一目标分支计算，与状态文案"目标 dev · 排在第 2 个"一致
		pos := make(map[string]int, len(queued))
		for _, e := range queued {
			pos[e.BaseRef]++
			rows = append(rows, []string{
				strconv.Itoa(pos[e.BaseRef]), "#" + strconv.Itoa(int(e.Pr)), dashText(e.BaseRef), shorten.Hash(e.HeadSha),
				e.Status, e.EnqueuedBy, ago(e.EnqueuedAt),
			})
		}
		a.table("顺序\tPR\t目标分支\thead\t状态\t入队者\t入队时间", rows)
	}
	if len(recent) > 0 {
		fmt.Fprintln(a.stdout, "\n最近结束：")
		rows := make([][]string, 0, len(recent))
		for _, e := range recent {
			result := "已合并 " + shorten.Hash(e.MergeSha)
			if e.State != mergeQueueMerged {
				result = "已移出"
			}
			rows = append(rows, []string{"#" + strconv.Itoa(int(e.Pr)), dashText(e.BaseRef), result, e.Reason, ago(e.FinishedAt)})
		}
		a.table("PR\t目标分支\t结果\t原因\t时间", rows)
	}
}
