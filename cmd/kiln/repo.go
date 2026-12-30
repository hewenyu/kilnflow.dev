package main

import (
	"context"
	"fmt"
	"strconv"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

// repo 列出仓库、刷新仓库目录或对一个仓库补对账。
func (a *app) repo(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "list", "":
		return a.repoList(ctx, rest)
	case "sync":
		fs := newFlags("repo sync")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "repo sync"); err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		resp, err := cl.SyncInstallations(ctx, req(&apiv1.SyncInstallationsRequest{}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok":            true,
				"installations": resp.Msg.Installations,
				"repos":         resp.Msg.Repos,
			})
		}
		fmt.Fprintf(a.stdout, "已刷新仓库：%d 个 installation，%d 个启用中的仓库\n", resp.Msg.Installations, resp.Msg.Repos)
	case "reconcile":
		return a.repoReconcile(ctx, rest)
	default:
		return usageErrorf("未知的子命令 repo %s", sub)
	}
	return nil
}

func (a *app) repoList(ctx context.Context, args []string) error {
	fs := newFlags("repo list")
	q := fs.String("q", "", "按仓库全名子串筛选（不区分大小写）")
	active := fs.Bool("active", false, "只显示启用中的仓库")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "repo list [--q Q] [--active]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListRepos(ctx, req(&apiv1.ListReposRequest{Query: *q, ActiveOnly: *active}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		repos := make([]map[string]any, 0, len(resp.Msg.Repos))
		for _, r := range resp.Msg.Repos {
			repos = append(repos, map[string]any{
				"id":              r.Id,
				"full_name":       r.FullName,
				"installation_id": r.InstallationId,
				"private":         r.Private,
				"default_branch":  r.DefaultBranch,
				"active":          r.Active,
			})
		}
		out := map[string]any{"ok": true, "repos": repos}
		if resp.Msg.LastSync != nil {
			out["last_sync"] = toSyncStatusJSON(resp.Msg.LastSync)
		}
		return a.writeJSON(out)
	}
	rows := make([][]string, 0, len(resp.Msg.Repos))
	for _, r := range resp.Msg.Repos {
		rows = append(rows, []string{
			r.FullName, r.DefaultBranch, boolText(r.Private, "private", "public"),
			strconv.FormatInt(r.InstallationId, 10), boolText(r.Active, "active", "inactive"),
		})
	}
	a.table("仓库\t默认分支\t可见性\tinstallation\t状态", rows)
	if ls := resp.Msg.LastSync; ls != nil {
		fmt.Fprintf(a.stdout, "最近刷新：%s（%s，%d installation / %d 仓库）",
			formatUnixShort(ls.At), ls.Actor, ls.Installations, ls.Repos)
		if ls.Error != "" {
			fmt.Fprintf(a.stdout, "，错误：%s", ls.Error)
		}
		fmt.Fprintln(a.stdout)
	}
	return nil
}

// repoReconcile 对一个仓库补对账（PLAN #7.3）。
func (a *app) repoReconcile(ctx context.Context, args []string) error {
	fs := newFlags("repo reconcile")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "repo reconcile owner/name"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ReconcileRepo(ctx, req(&apiv1.ReconcileRepoRequest{Repo: pos[0]}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":       true,
			"repo":     m.Repo,
			"baseline": m.Baseline,
			"branches": m.Branches,
			"tags":     m.Tags,
			"pulls":    m.Pulls,
			"runs":     m.Runs,
		})
	}
	fmt.Fprintf(a.stdout, "%s：%d 个分支、%d 个 tag、%d 个打开的 PR，补上 %d 个 run\n", m.Repo, m.Branches, m.Tags, m.Pulls, m.Runs)
	if m.Baseline {
		fmt.Fprintln(a.stdout, "这是第一次对账：之前没有记录过的 ref 只记录为基线，不构建")
	}
	return nil
}

// cache 管理仓库缓存：目前只有 bump。
func (a *app) cache(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub != "bump" {
		if sub != "" {
			return usageErrorf("未知的子命令 cache %s\n用法：kiln cache bump REPO", sub)
		}
		return usageErrorf("用法：kiln cache bump REPO")
	}
	fs := newFlags("cache bump")
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cache bump REPO"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.BumpCacheSalt(ctx, req(&apiv1.BumpCacheSaltRequest{Repo: pos[0]})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "repo": pos[0]})
	}
	fmt.Fprintln(a.stdout, "已更换", pos[0], "的缓存盐，之后的 job 不再命中旧缓存")
	return nil
}

// outbox 查看或重试待发送的 GitHub 请求。
func (a *app) outbox(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "retry" {
		return a.outboxRetry(ctx, rest)
	}
	fs := newFlags("outbox")
	state := fs.String("state", "", "pending | dead | done")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "outbox [--state dead|pending|done]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListOutbox(ctx, req(&apiv1.ListOutboxRequest{State: *state}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		items := make([]map[string]any, 0, len(resp.Msg.Items))
		for _, it := range resp.Msg.Items {
			items = append(items, map[string]any{
				"id":         it.Id,
				"dedupe_key": it.DedupeKey,
				"kind":       it.Kind,
				"state":      it.State,
				"attempts":   it.Attempts,
				"last_error": it.LastError,
				"updated_at": it.UpdatedAt,
			})
		}
		return a.writeJSON(map[string]any{"ok": true, "items": items})
	}
	rows := make([][]string, 0, len(resp.Msg.Items))
	for _, it := range resp.Msg.Items {
		rows = append(rows, []string{
			strconv.FormatInt(it.Id, 10), it.State, it.DedupeKey, strconv.Itoa(int(it.Attempts)),
			ago(it.UpdatedAt), truncate(it.LastError, 80),
		})
	}
	a.table("ID\t状态\tkey\t次数\t更新\t错误", rows)
	return nil
}

func (a *app) outboxRetry(ctx context.Context, args []string) error {
	fs := newFlags("outbox retry")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "outbox retry ID"); err != nil {
		return err
	}
	id, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.RetryOutbox(ctx, req(&apiv1.RetryOutboxRequest{Id: id})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "id": id})
	}
	fmt.Fprintln(a.stdout, "已重新排队")
	return nil
}
