package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

// maxSecretSize 是从标准输入读取 secret 值的上限。
const maxSecretSize = 1 << 20

const scopeUsage = `用法：kiln scope [list] [--json]

  scope list                                一览全部已安装账号、有配置的仓库与 environment 及其变量/secret 数量
`

// scopeCmd 一览全部配置作用域。
func (a *app) scopeCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, scopeUsage)
		return nil
	case "", "list":
		fs := newFlags("scope list")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "scope list"); err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		resp, err := cl.ListConfigScopes(ctx, req(&apiv1.ListConfigScopesRequest{}))
		if err != nil {
			return err
		}
		m := resp.Msg
		if a.jsonOutput {
			toJSON := func(list []*apiv1.ConfigScopeSummary) []map[string]any {
				out := make([]map[string]any, 0, len(list))
				for _, s := range list {
					out = append(out, map[string]any{
						"kind":          s.Kind,
						"account":       s.Account,
						"repo":          s.Repo,
						"environment":   s.Environment,
						"label":         s.Label,
						"vars_count":    s.VarsCount,
						"secrets_count": s.SecretsCount,
						"docker":        s.Docker,
					})
				}
				return out
			}
			return a.writeJSON(map[string]any{
				"ok":           true,
				"accounts":     toJSON(m.Accounts),
				"repos":        toJSON(m.Repos),
				"environments": toJSON(m.Environments),
			})
		}
		rows := make([][]string, 0, len(m.Accounts)+len(m.Repos)+len(m.Environments))
		add := func(list []*apiv1.ConfigScopeSummary) {
			for _, s := range list {
				label := s.Label
				if s.Docker {
					label += " [docker]"
				}
				rows = append(rows, []string{s.Kind, label, strconv.Itoa(int(s.VarsCount)), strconv.Itoa(int(s.SecretsCount))})
			}
		}
		add(m.Accounts)
		add(m.Repos)
		add(m.Environments)
		a.table("类型\t作用域\t变量数\tsecret 数", rows)
		return nil
	default:
		return usageErrorf("未知的子命令 scope %s\n%s", sub, scopeUsage)
	}
}

// secret 管理 secret：set（值从标准输入读取）、list、delete。
func (a *app) secret(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	fs := newFlags("secret " + sub)
	scope := scopeFlags(fs)
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		return a.secretSet(ctx, pos, scope)
	case "list":
		if err := noExtraArgs(pos, "secret list (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
		sc, err := scope()
		if err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		resp, err := cl.ListSecrets(ctx, req(&apiv1.ListSecretsRequest{Scope: sc}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			items := make([]map[string]any, 0, len(resp.Msg.Secrets))
			for _, s := range resp.Msg.Secrets {
				items = append(items, map[string]any{"name": s.Name, "updated_at": s.UpdatedAt})
			}
			return a.writeJSON(map[string]any{"ok": true, "secrets": items})
		}
		rows := make([][]string, 0, len(resp.Msg.Secrets))
		for _, s := range resp.Msg.Secrets {
			rows = append(rows, []string{s.Name, time.Unix(s.UpdatedAt, 0).Format("2006-01-02 15:04")})
		}
		a.table("名称\t更新时间", rows)
	case "delete":
		if err := exactArgs(pos, 1, "secret delete NAME (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
		sc, err := scope()
		if err != nil {
			return err
		}
		cl, err := a.client()
		if err != nil {
			return err
		}
		if _, err := cl.DeleteSecret(ctx, req(&apiv1.DeleteSecretRequest{Scope: sc, Name: pos[0]})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "deleted": true})
		}
		fmt.Fprintln(a.stdout, "已删除", pos[0])
	default:
		if sub != "" {
			return usageErrorf("未知的子命令 secret %s\n用法：kiln secret set|list|delete", sub)
		}
		return usageErrorf("用法：kiln secret set|list|delete")
	}
	return nil
}

func (a *app) secretSet(ctx context.Context, pos []string, scope func() (*apiv1.Scope, error)) error {
	if err := need(pos, 1, "secret set NAME (--account A | --repo R) [--env E]"); err != nil {
		return err
	}
	if len(pos) > 1 {
		// 例如 kiln secret set NAME VALUE：VALUE 会被忽略，实际保存的是标准输入的内容。多余的参数可能就是 secret 的值，不输出
		return usageErrorf("多余的参数：secret 的值从标准输入读取，不要写在命令行中")
	}
	sc, err := scope()
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	if !a.jsonOutput {
		if _, ok := terminalFd(a.stdin); ok {
			fmt.Fprintf(a.stderr, "输入 %s 的值，以 Ctrl-D 结束：\n", pos[0])
		}
	}
	b, err := io.ReadAll(io.LimitReader(a.stdin, maxSecretSize+1))
	if err != nil {
		return fmt.Errorf("读取 secret 的值：%w", err)
	}
	if len(b) > maxSecretSize {
		return usageErrorf("secret 的值超过 %d 字节", maxSecretSize)
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return usageErrorf("值为空")
	}
	if _, err := cl.SetSecret(ctx, req(&apiv1.SetSecretRequest{Scope: sc, Name: pos[0], Value: v})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "saved": true})
	}
	fmt.Fprintln(a.stdout, "已保存", pos[0])
	return nil
}

// variable 管理变量：set、list、delete。
func (a *app) variable(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	fs := newFlags("var " + sub)
	scope := scopeFlags(fs)
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		if err := need(pos, 2, "var set NAME VALUE (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
	case "delete":
		if err := need(pos, 1, "var delete NAME (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
	case "list":
	default:
		if sub != "" {
			return usageErrorf("未知的子命令 var %s\n用法：kiln var set|list|delete", sub)
		}
		return usageErrorf("用法：kiln var set|list|delete")
	}
	sc, err := scope()
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		if err := exactArgs(pos, 2, "var set NAME VALUE (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
	case "delete":
		if err := exactArgs(pos, 1, "var delete NAME (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
	case "list":
		if err := noExtraArgs(pos, "var list (--account A | --repo R) [--env E]"); err != nil {
			return err
		}
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		if _, err := cl.SetVariable(ctx, req(&apiv1.SetVariableRequest{Scope: sc, Name: pos[0], Value: pos[1]})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "value": pos[1]})
		}
		fmt.Fprintln(a.stdout, "已保存", pos[0])
	case "delete":
		if _, err := cl.DeleteVariable(ctx, req(&apiv1.DeleteVariableRequest{Scope: sc, Name: pos[0]})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": pos[0], "deleted": true})
		}
		fmt.Fprintln(a.stdout, "已删除", pos[0])
	default:
		resp, err := cl.ListVariables(ctx, req(&apiv1.ListVariablesRequest{Scope: sc}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			items := make([]map[string]any, 0, len(resp.Msg.Variables))
			for _, v := range resp.Msg.Variables {
				items = append(items, map[string]any{"name": v.Name, "value": v.Value})
			}
			return a.writeJSON(map[string]any{"ok": true, "variables": items})
		}
		rows := make([][]string, 0, len(resp.Msg.Variables))
		for _, v := range resp.Msg.Variables {
			rows = append(rows, []string{v.Name, v.Value})
		}
		a.table("名称\t值", rows)
	}
	return nil
}

func (a *app) parseEnvTarget(name, usage string, rest []string, withPolicy bool) (envName, acc, repo string, refs, publish multi, err error) {
	fs := newFlags(name)
	accF := fs.String("account", "", "账号级 environment")
	repoF := fs.String("repo", "", "仓库级 environment（owner/name）")
	if withPolicy {
		fs.Var(&refs, "ref", "允许的 ref（glob，可重复），例如 'refs/tags/v*'")
		fs.Var(&publish, "publish-to", "允许发布到的仓库 owner/name（可重复）")
	}
	pos, err := a.parse(fs, rest)
	if err != nil {
		return "", "", "", nil, nil, err
	}
	if err := exactArgs(pos, 1, usage); err != nil {
		return "", "", "", nil, nil, err
	}
	acc, repo = *accF, *repoF
	if acc == "" && repo == "" {
		return "", "", "", nil, nil, usageErrorf("需要 --account 或 --repo")
	}
	if acc != "" && repo != "" {
		return "", "", "", nil, nil, usageErrorf("--account 和 --repo 不能同时指定")
	}
	return pos[0], acc, repo, refs, publish, nil
}

// environment 管理 environment：set、list、delete。
func (a *app) environment(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	var (
		envName, acc, repo string
		refs, publish      multi
	)
	switch sub {
	case "set":
		envName, acc, repo, refs, publish, err = a.parseEnvTarget("env set", "env set NAME (--account A | --repo R) [--ref P] [--publish-to R]", rest, true)
		if err != nil {
			return err
		}
	case "delete":
		envName, acc, repo, _, _, err = a.parseEnvTarget("env delete", "env delete NAME (--account A | --repo R)", rest, false)
		if err != nil {
			return err
		}
	case "list", "":
		fs := newFlags("env list")
		accF := fs.String("account", "", "只列出指定账号的 environment")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "env list [--account A]"); err != nil {
			return err
		}
		acc = *accF
	default:
		return usageErrorf("未知的子命令 env %s\n用法：kiln env set|list|delete", sub)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		env := &apiv1.Environment{
			Name: envName, Account: acc, Repo: repo, RefPolicy: refs, AllowedPublishRepos: publish,
		}
		if _, err := cl.UpsertEnvironment(ctx, req(&apiv1.UpsertEnvironmentRequest{Environment: env})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok": true,
				"environment": map[string]any{
					"name":                  env.Name,
					"account":               env.Account,
					"repo":                  env.Repo,
					"ref_policy":            nonNilSlice(env.RefPolicy),
					"allowed_publish_repos": nonNilSlice(env.AllowedPublishRepos),
				},
			})
		}
		fmt.Fprintln(a.stdout, "已保存 environment", envName)
	case "delete":
		sc := &apiv1.Scope{Account: acc, Repo: repo, Environment: envName}
		if _, err := cl.DeleteEnvironment(ctx, req(&apiv1.DeleteEnvironmentRequest{Scope: sc})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "name": envName, "deleted": true})
		}
		fmt.Fprintln(a.stdout, "已删除 environment", envName)
	default:
		resp, err := cl.ListEnvironments(ctx, req(&apiv1.ListEnvironmentsRequest{Account: acc}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			items := make([]map[string]any, 0, len(resp.Msg.Environments))
			for _, e := range resp.Msg.Environments {
				items = append(items, map[string]any{
					"name":                  e.Name,
					"account":               e.Account,
					"repo":                  e.Repo,
					"ref_policy":            nonNilSlice(e.RefPolicy),
					"allowed_publish_repos": nonNilSlice(e.AllowedPublishRepos),
				})
			}
			return a.writeJSON(map[string]any{"ok": true, "environments": items})
		}
		rows := make([][]string, 0, len(resp.Msg.Environments))
		for _, e := range resp.Msg.Environments {
			scope := e.Repo
			if scope == "" {
				scope = e.Account + "（账号级）"
			}
			rows = append(rows, []string{
				e.Name, scope, strings.Join(e.RefPolicy, ","), strings.Join(e.AllowedPublishRepos, ","),
			})
		}
		a.table("名称\t作用域\tref\t允许发布到", rows)
	}
	return nil
}
