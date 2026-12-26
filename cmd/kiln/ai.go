package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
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
	case "reconcile":
		return a.aiReconcile(ctx, rest)
	default:
		return usageErrorf("用法：kiln ai reviews|show|review|rerun|cancel|reconcile ...")
	}
}

func (a *app) aiReviews(ctx context.Context, args []string) error {
	fs := newFlags("ai reviews")
	repo := fs.String("repo", "", "仓库（owner/name）")
	state := fs.String("state", "", "状态筛选")
	limit := int32Flag(fs, "n", 30, "最多显示条数")
	if _, err := a.parse(fs, args); err != nil {
		return err
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.ListAIReviews(ctx, req(&apiv1.ListAIReviewsRequest{
		Repo:  *repo,
		State: *state,
		Limit: *limit,
	}))
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(resp.Msg.Runs))
	for _, r := range resp.Msg.Runs {
		target := shorten.Hash(r.HeadSha)
		if r.PrNumber > 0 {
			target = fmt.Sprintf("#%d@%s", r.PrNumber, shorten.Hash(r.HeadSha))
		}
		rows = append(rows, []string{
			strconv.FormatInt(r.Id, 10),
			r.Repo,
			target,
			r.Provider,
			r.State,
			r.Verdict,
			time.Unix(r.CreatedAt, 0).Format(time.DateTime),
		})
	}
	a.table("ID\t仓库\tPR/提交\t驱动\t状态\t结论\t创建时间", rows)
	return nil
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
	resp, err := cli.GetAIReview(ctx, req(&apiv1.GetAIReviewRequest{Id: id}))
	if err != nil {
		return err
	}
	r := resp.Msg.Run
	fmt.Fprintf(a.stdout, "ID: %d\n仓库: %s\n驱动: %s", r.Id, r.Repo, r.Provider)
	if r.Model != "" {
		fmt.Fprintf(a.stdout, "（%s）", r.Model)
	}
	fmt.Fprintf(a.stdout, "\n状态: %s\n结论: %s\n规则提交: %s\n", r.State, r.Verdict, shorten.Hash(r.RulesCommit))
	if r.ReviewState != "" {
		fmt.Fprintf(a.stdout, "PR Review 状态: %s\n", r.ReviewState)
	}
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
	pr := int32Flag(fs, "pr", 0, "PR 编号")
	ref := fs.String("ref", "", "分支或 tag")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "ai review REPO (--pr N | --ref REF)"); err != nil {
		return err
	}
	if *pr < 0 {
		return usageErrorf("PR 编号必须为正整数：%d", *pr)
	}
	if *pr == 0 && *ref == "" {
		return usageErrorf("需要指定 --pr N 或 --ref REF")
	}
	if *pr > 0 && *ref != "" {
		return usageErrorf("--pr 与 --ref 不能同时指定")
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.TriggerAIReview(ctx, req(&apiv1.TriggerAIReviewRequest{
		Repo:     pos[0],
		PrNumber: *pr,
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
	resp, err := cli.RerunAIReview(ctx, req(&apiv1.RerunAIReviewRequest{Id: id}))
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
	resp, err := cli.CancelAIReview(ctx, req(&apiv1.CancelAIReviewRequest{Id: id, Reason: *reason}))
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "已取消 AI 审计 #%d（状态：%s）\n", resp.Msg.Run.Id, resp.Msg.Run.State)
	return nil
}

func (a *app) aiReconcile(ctx context.Context, args []string) error {
	fs := newFlags("ai reconcile")
	republish := fs.Bool("republish", false, "若 GitHub 上未找到幂等标记，则重新入队发送 PR review")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "ai reconcile ID [--republish]"); err != nil {
		return err
	}
	id, err := parseID(pos[0])
	if err != nil || id <= 0 {
		return usageErrorf("需要数字 ID：%s", pos[0])
	}
	action := "recheck"
	if *republish {
		action = "republish"
	}
	cli, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cli.ReconcileAIReview(ctx, req(&apiv1.ReconcileAIReviewRequest{Id: id, Action: action}))
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "已核对 AI 审计 #%d（review 状态：%s）\n", resp.Msg.Run.Id, resp.Msg.Run.ReviewState)
	return nil
}
