package main

import (
	"context"
	"fmt"
	"strconv"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

// statusCmd 查看系统总览（别名 overview）。
func (a *app) statusCmd(ctx context.Context, args []string) error {
	fs := newFlags("status")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "status"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetOverview(ctx, req(&apiv1.GetOverviewRequest{}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		runsToJSON := func(list []*apiv1.Run) []map[string]any {
			out := make([]map[string]any, 0, len(list))
			for _, r := range list {
				out = append(out, toRunJSON(r))
			}
			return out
		}
		setup := make([]map[string]any, 0, len(m.Setup))
		for _, s := range m.Setup {
			setup = append(setup, map[string]any{"key": s.Key, "done": s.Done})
		}
		st := m.GetStats_24H()
		rc := m.GetRunnerCounts()
		return a.writeJSON(map[string]any{
			"ok": true,
			"stats_24h": map[string]any{
				"total":     st.GetTotal(),
				"succeeded": st.GetSucceeded(),
				"failed":    st.GetFailed(),
				"cancelled": st.GetCancelled(),
				"active":    st.GetActive(),
			},
			"running":  runsToJSON(m.Running),
			"queued":   runsToJSON(m.Queued),
			"failures": runsToJSON(m.Failures),
			"runner_counts": map[string]any{
				"total":        rc.GetTotal(),
				"online":       rc.GetOnline(),
				"accepting":    rc.GetAccepting(),
				"paused":       rc.GetPaused(),
				"offline":      rc.GetOffline(),
				"revoked":      rc.GetRevoked(),
				"running_jobs": rc.GetRunningJobs(),
			},
			"outbox_dead": m.OutboxDead,
			"setup":       setup,
			"setup_done":  m.SetupDone,
		})
	}
	st := m.GetStats_24H()
	rc := m.GetRunnerCounts()
	fmt.Fprintf(a.stdout, "过去 24 小时：共 %d 次运行（成功 %d，失败 %d，取消 %d，进行中 %d）\n",
		st.GetTotal(), st.GetSucceeded(), st.GetFailed(), st.GetCancelled(), st.GetActive())
	fmt.Fprintf(a.stdout, "Runner：共 %d 台（在线 %d，接单中 %d，暂停 %d，离线 %d，吊销 %d，执行中任务 %d）\n",
		rc.GetTotal(), rc.GetOnline(), rc.GetAccepting(), rc.GetPaused(), rc.GetOffline(), rc.GetRevoked(), rc.GetRunningJobs())
	if m.OutboxDead > 0 {
		fmt.Fprintf(a.stdout, "Outbox 失败请求：%d 条（运行 kiln outbox --state dead 查看）\n", m.OutboxDead)
	}
	if len(m.Setup) > 0 {
		fmt.Fprintf(a.stdout, "\n初始设置（%d/%d 已完成）：\n", m.SetupDone, len(m.Setup))
		for _, it := range m.Setup {
			mark := "[ ]"
			if it.Done {
				mark = "[x]"
			}
			fmt.Fprintf(a.stdout, "  %s %s\n", mark, it.Key)
		}
	}
	printRunSection := func(title string, runs []*apiv1.Run) {
		if len(runs) == 0 {
			return
		}
		fmt.Fprintf(a.stdout, "\n%s：\n", title)
		rows := make([][]string, 0, len(runs))
		for _, r := range runs {
			rows = append(rows, []string{"#" + strconv.FormatInt(r.Id, 10), r.State, r.Repo, r.Workflow, r.Ref, shorten.Hash(r.Sha), ago(r.CreatedAt)})
		}
		a.table("RUN\t状态\t仓库\tworkflow\tref\tcommit\t创建", rows)
	}
	printRunSection("进行中", m.Running)
	printRunSection("排队中", m.Queued)
	printRunSection("最近失败", m.Failures)
	return nil
}

// opsCmd 查看 Server 运维信息。
func (a *app) opsCmd(ctx context.Context, args []string) error {
	fs := newFlags("ops")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "ops"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetOpsInfo(ctx, req(&apiv1.GetOpsInfoRequest{}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		out := map[string]any{
			"ok":                    true,
			"version":               m.Version,
			"public_url":            m.PublicUrl,
			"app_slug":              m.AppSlug,
			"oauth_enabled":         m.OauthEnabled,
			"master_key_configured": m.MasterKeyConfigured,
			"outbox_pending":        m.OutboxPending,
			"outbox_dead":           m.OutboxDead,
		}
		if m.LastSync != nil {
			out["last_sync"] = toSyncStatusJSON(m.LastSync)
		}
		return a.writeJSON(out)
	}
	fmt.Fprintf(a.stdout, "版本：%s\n", dashText(m.Version))
	fmt.Fprintf(a.stdout, "公网地址：%s\n", dashText(m.PublicUrl))
	fmt.Fprintf(a.stdout, "GitHub App：%s\n", dashText(m.AppSlug))
	fmt.Fprintf(a.stdout, "GitHub OAuth：%s\n", boolText(m.OauthEnabled, "已启用", "未启用"))
	fmt.Fprintf(a.stdout, "主密钥（KILN_MASTER_KEY）：%s\n", boolText(m.MasterKeyConfigured, "已配置", "未配置"))
	fmt.Fprintf(a.stdout, "Outbox：pending %d，dead %d\n", m.OutboxPending, m.OutboxDead)
	if m.LastSync != nil {
		fmt.Fprintf(a.stdout, "最近仓库刷新：%s（%s，%d installation / %d 仓库）",
			formatUnixShort(m.LastSync.At), m.LastSync.Actor, m.LastSync.Installations, m.LastSync.Repos)
		if m.LastSync.Error != "" {
			fmt.Fprintf(a.stdout, "，错误：%s", m.LastSync.Error)
		}
		fmt.Fprintln(a.stdout)
	}
	return nil
}

func toSyncStatusJSON(s *apiv1.RepoSyncStatus) map[string]any {
	if s == nil {
		return nil
	}
	return map[string]any{
		"at":            s.At,
		"actor":         s.Actor,
		"installations": s.Installations,
		"repos":         s.Repos,
		"error":         s.Error,
	}
}
