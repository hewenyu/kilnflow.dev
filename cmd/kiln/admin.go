package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const adminUsage = `用法：kiln admin <子命令> [参数] [--json]

  admin [status]                            管理员绑定的 GitHub 账号和 Dashboard 的 admin token 登录状态
  admin token-login on|off                  开启 / 关闭 Dashboard 的 admin token 登录
  admin unbind                              解除绑定的 GitHub 账号（同时恢复 admin token 登录）
  admin members                             列出有权限登录 Dashboard 的成员、角色与最近登录时间
  admin activity [--actor A] [--before ID] [-n 50]
                                            查看审计日志（支持按操作者筛选与游标翻页）
`

// admin：管理员绑定的 GitHub 账号、Dashboard 登录方式、成员与审计日志（PLAN #16.5）。
func (a *app) admin(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, adminUsage)
		return nil
	case "", "status":
		pos, err := a.parse(newFlags("admin status"), rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "admin [status]"); err != nil {
			return err
		}
		return a.adminStatus(ctx)
	case "token-login":
		pos, err := a.parse(newFlags("admin token-login"), rest)
		if err != nil {
			return err
		}
		if len(pos) != 1 || (pos[0] != "on" && pos[0] != "off") {
			return usageErrorf("用法：kiln admin token-login on|off")
		}
		return a.adminTokenLogin(ctx, pos[0] == "on")
	case "unbind":
		pos, err := a.parse(newFlags("admin unbind"), rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "admin unbind"); err != nil {
			return err
		}
		return a.adminUnbind(ctx)
	case "members":
		return a.adminMembers(ctx, rest)
	case "activity":
		return a.adminActivity(ctx, rest)
	}
	return usageErrorf("未知的子命令 admin %s\n%s", sub, adminUsage)
}

func (a *app) adminStatus(ctx context.Context) error {
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetAdminBinding(ctx, req(&apiv1.GetAdminBindingRequest{}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":           true,
			"bound":        m.Bound,
			"github_id":    m.GithubId,
			"github_login": m.GithubLogin,
			"token_login":  m.TokenLogin,
			"bound_at":     m.BoundAt,
			"bound_by":     m.BoundBy,
		})
	}
	if !m.Bound {
		fmt.Fprintln(a.stdout, "GitHub 账号：未绑定（在 Dashboard 的 设置 → 登录与身份 中绑定）")
		fmt.Fprintln(a.stdout, "Dashboard admin token 登录：开启（没有绑定时总是开启）")
		return nil
	}
	fmt.Fprintf(a.stdout, "GitHub 账号：%s（ID %d），%s 由 %s 绑定\n", m.GithubLogin, m.GithubId,
		time.Unix(m.BoundAt, 0).Local().Format("2006-01-02 15:04"), m.BoundBy)
	if m.TokenLogin {
		fmt.Fprintln(a.stdout, "Dashboard admin token 登录：开启")
	} else {
		fmt.Fprintln(a.stdout, "Dashboard admin token 登录：关闭（只能用 GitHub 登录；kiln admin token-login on 可以恢复）")
	}
	return nil
}

func (a *app) adminTokenLogin(ctx context.Context, on bool) error {
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.SetTokenLogin(ctx, req(&apiv1.SetTokenLoginRequest{Enabled: on})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "token_login": on})
	}
	if on {
		fmt.Fprintln(a.stdout, "已开启 Dashboard 的 admin token 登录")
	} else {
		fmt.Fprintln(a.stdout, "已关闭 Dashboard 的 admin token 登录：只能用绑定的 GitHub 账号登录，已用 admin token 登录的会话随即失效。CLI 不受影响")
	}
	return nil
}

func (a *app) adminUnbind(ctx context.Context) error {
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.UnbindAdmin(ctx, req(&apiv1.UnbindAdminRequest{})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "bound": false, "token_login": true})
	}
	fmt.Fprintln(a.stdout, "已解除绑定，Dashboard 的 admin token 登录已恢复")
	return nil
}

func (a *app) adminMembers(ctx context.Context, args []string) error {
	fs := newFlags("admin members")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "admin members"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListMembers(ctx, req(&apiv1.ListMembersRequest{}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		members := make([]map[string]any, 0, len(m.Members))
		for _, item := range m.Members {
			members = append(members, map[string]any{
				"login":         item.Login,
				"role":          item.Role,
				"bound":         item.Bound,
				"source":        item.Source,
				"last_login_at": item.LastLoginAt,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":      true,
			"members": members,
			"admins":  m.Admins,
			"users":   m.Users,
			"bound":   m.Bound,
		})
	}
	rows := make([][]string, 0, len(m.Members))
	for _, item := range m.Members {
		rows = append(rows, []string{
			item.Login, item.Role, item.Source, boolText(item.Bound, "是", "-"), formatUnixShort(item.LastLoginAt),
		})
	}
	a.table("账号\t角色\t来源\t已绑定\t最近登录", rows)
	fmt.Fprintf(a.stdout, "共 %d 名管理员，%d 名成员\n", m.Admins, m.Users)
	return nil
}

func (a *app) adminActivity(ctx context.Context, args []string) error {
	fs := newFlags("admin activity")
	actor := fs.String("actor", "", "按操作者筛选")
	before := fs.Int64("before", 0, "只返回 ID 小于该值的记录（翻页游标）")
	limit := int32Flag(fs, "n", 50, "每页条数")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "admin activity [--actor A] [--before ID] [-n 50]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListAuditLog(ctx, req(&apiv1.ListAuditLogRequest{
		Actor:    *actor,
		BeforeId: *before,
		Limit:    *limit,
	}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		entries := make([]map[string]any, 0, len(m.Entries))
		for _, e := range m.Entries {
			var detail any
			if e.DetailJson != "" {
				_ = json.Unmarshal([]byte(e.DetailJson), &detail)
			}
			entries = append(entries, map[string]any{
				"id":          e.Id,
				"actor":       e.Actor,
				"action":      e.Action,
				"detail_json": e.DetailJson,
				"detail":      detail,
				"created_at":  e.CreatedAt,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":             true,
			"entries":        entries,
			"actors":         nonNilSlice(m.Actors),
			"next_before_id": m.NextBeforeId,
			"has_more":       m.HasMore,
		})
	}
	rows := make([][]string, 0, len(m.Entries))
	for _, e := range m.Entries {
		rows = append(rows, []string{
			"#" + strconv.FormatInt(e.Id, 10), formatUnixShort(e.CreatedAt), e.Actor, e.Action, truncate(e.DetailJson, 80),
		})
	}
	a.table("ID\t时间\t操作者\t动作\t详情", rows)
	if m.HasMore && m.NextBeforeId > 0 {
		fmt.Fprintf(a.stdout, "更多记录：kiln admin activity --before %d\n", m.NextBeforeId)
	}
	return nil
}
