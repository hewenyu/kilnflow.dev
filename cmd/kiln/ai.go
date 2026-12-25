package main

import (
	"context"
	"fmt"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func (a *app) aiCmd(ctx context.Context, args []string) error {
	sub, rest := splitSub(args)
	switch sub {
	case "reviews":
		return a.aiReviews(ctx, rest)
	case "show":
		return a.aiShow(ctx, rest)
	case "review":
		return a.aiTrigger(ctx, rest)
	case "rerun":
		return a.aiRerun(ctx, rest)
	case "cancel":
		return a.aiCancel(ctx, rest)
	default:
		return usageErrorf("用法：kiln ai reviews|show|review|rerun|cancel ...")
	}
}

func (a *app) aiReviews(ctx context.Context, args []string) error {
	fs := newFlags("ai reviews")
	repo := fs.String("repo", "", "仓库（owner/name）")
	state := fs.String("state", "", "状态筛选")
	limit := fs.Int("n", 30, "最多显示条数")
	if _, err := a.parse(fs, args); err != nil {
		return err
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.ListAIReviews(ctx, connect.NewRequest(&apiv1.ListAIReviewsRequest{
		Repo:  *repo,
		State: *state,
		Limit: int32(*limit), //nolint:gosec // limit 是命令行显示条数
	}))
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tREPO\tPR/SHA\tPROVIDER\tSTATE\tVERDICT\tCREATED")
	for _, r := range resp.Msg.Runs {
		target := shortSHA(r.HeadSha)
		if r.PrNumber > 0 {
			target = fmt.Sprintf("#%d@%s", r.PrNumber, shortSHA(r.HeadSha))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Id, r.Repo, target, r.Provider, r.State, r.Verdict,
			time.Unix(r.CreatedAt, 0).Format(time.DateTime))
	}
	return tw.Flush()
}

func (a *app) aiShow(ctx context.Context, args []string) error {
	if err := need(args, 1, "ai show ID"); err != nil {
		return err
	}
	id, err := parseID(args[0])
	if err != nil || id <= 0 {
		return usageErrorf("需要数字 ID：%s", args[0])
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.GetAIReview(ctx, connect.NewRequest(&apiv1.GetAIReviewRequest{Id: id}))
	if err != nil {
		return err
	}
	r := resp.Msg.Run
	fmt.Fprintf(a.stdout, "ID: %d\n仓库: %s\n驱动: %s", r.Id, r.Repo, r.Provider)
	if r.Model != "" {
		fmt.Fprintf(a.stdout, "（%s）", r.Model)
	}
	fmt.Fprintf(a.stdout, "\n状态: %s\n结论: %s\n规则提交: %s\n", r.State, r.Verdict, shortSHA(r.RulesCommit))
	if r.ConfigError != "" {
		fmt.Fprintf(a.stdout, "配置错误: %s\n", r.ConfigError)
	}
	if r.StateReason != "" {
		fmt.Fprintf(a.stdout, "原因: %s\n", r.StateReason)
	}
	if r.ReviewUrl != "" {
		fmt.Fprintf(a.stdout, "PR Review: %s\n", r.ReviewUrl)
	}
	if len(resp.Msg.Attempts) > 0 {
		fmt.Fprintln(a.stdout, "\nAttempts:")
		for _, att := range resp.Msg.Attempts {
			fmt.Fprintf(a.stdout, "  #%d (epoch %d): %s session=%s\n", att.Number, att.Epoch, att.Phase, att.SessionId)
		}
	}
	return nil
}

func (a *app) aiTrigger(ctx context.Context, args []string) error {
	fs := newFlags("ai review")
	pr := fs.Int("pr", 0, "PR 编号")
	ref := fs.String("ref", "", "分支或 tag")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "ai review REPO (--pr N | --ref REF)"); err != nil {
		return err
	}
	if *pr == 0 && *ref == "" {
		return usageErrorf("需要指定 --pr N 或 --ref REF")
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.TriggerAIReview(ctx, connect.NewRequest(&apiv1.TriggerAIReviewRequest{
		Repo:     pos[0],
		PrNumber: int32(*pr), //nolint:gosec // PR 编号远小于 int32 上限
		Ref:      *ref,
	}))
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "已创建 AI 审计 #%d（状态：%s）\n", resp.Msg.Run.Id, resp.Msg.Run.State)
	return nil
}

func (a *app) aiRerun(ctx context.Context, args []string) error {
	if err := need(args, 1, "ai rerun ID"); err != nil {
		return err
	}
	id, err := parseID(args[0])
	if err != nil || id <= 0 {
		return usageErrorf("需要数字 ID：%s", args[0])
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.RerunAIReview(ctx, connect.NewRequest(&apiv1.RerunAIReviewRequest{Id: id}))
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "已重跑 AI 审计 #%d → #%d（状态：%s）\n", id, resp.Msg.Run.Id, resp.Msg.Run.State)
	return nil
}

func (a *app) aiCancel(ctx context.Context, args []string) error {
	fs := newFlags("ai cancel")
	reason := fs.String("reason", "", "取消原因")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "ai cancel ID [--reason 原因]"); err != nil {
		return err
	}
	id, err := parseID(pos[0])
	if err != nil || id <= 0 {
		return usageErrorf("需要数字 ID：%s", pos[0])
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.CancelAIReview(ctx, connect.NewRequest(&apiv1.CancelAIReviewRequest{Id: id, Reason: *reason}))
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "已取消 AI 审计 #%d（状态：%s）\n", resp.Msg.Run.Id, resp.Msg.Run.State)
	return nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
