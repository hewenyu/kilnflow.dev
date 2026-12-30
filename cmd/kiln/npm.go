package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

// npmCmd 管理账号级 npm 配置（PLAN #27.2）：set（token 从标准输入读取）、list、delete。
// release.npm 发布到 @<scope>/<name>，registry、scope、token 都来自这里，workflow 中不写凭据。
func (a *app) npmCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	var account, scope, registry string
	switch sub {
	case "set":
		fs := newFlags("npm set")
		accF := fs.String("account", "", "账号（GitHub 用户或组织）")
		scopeF := fs.String("scope", "", "npm scope，如 @your-scope")
		regF := fs.String("registry", "", "registry 地址（默认 https://registry.npmjs.org/）")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return usageErrorf("多余的参数：npm token 仅从标准输入读取，不要写在命令行参数中")
		}
		account, scope, registry = *accF, *scopeF, *regF
		if account == "" || scope == "" {
			return usageErrorf("用法：kiln npm set --account A --scope @SCOPE [--registry URL]（token 从标准输入读取）")
		}
	case "delete":
		fs := newFlags("npm delete")
		accF := fs.String("account", "", "账号（GitHub 用户或组织）")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "npm delete --account A"); err != nil {
			return err
		}
		account = *accF
		if account == "" {
			return usageErrorf("用法：kiln npm delete --account A")
		}
	case "list", "":
		fs := newFlags("npm list")
		pos, err := a.parse(fs, rest)
		if err != nil {
			return err
		}
		if err := noExtraArgs(pos, "npm list"); err != nil {
			return err
		}
	default:
		return usageErrorf("未知的子命令 npm %s\n用法：kiln npm set|list|delete", sub)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	switch sub {
	case "set":
		if !a.jsonOutput {
			if _, ok := terminalFd(a.stdin); ok {
				fmt.Fprintln(a.stderr, "输入 npm token（需要能免 OTP 发布），以 Ctrl-D 结束：")
			}
		}
		b, err := io.ReadAll(io.LimitReader(a.stdin, maxSecretSize+1))
		if err != nil {
			return fmt.Errorf("读取 token：%w", err)
		}
		if len(b) > maxSecretSize {
			return usageErrorf("token 超过 %d 字节", maxSecretSize)
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return usageErrorf("token 为空")
		}
		resp, err := cl.SetNpmAccount(ctx, req(&apiv1.SetNpmAccountRequest{Account: account, Scope: scope, Registry: registry, Token: token}))
		if err != nil {
			return err
		}
		acct := resp.Msg.GetAccount()
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok": true,
				"account": map[string]any{
					"account":    acct.GetAccount(),
					"scope":      acct.GetScope(),
					"registry":   acct.GetRegistry(),
					"updated_by": acct.GetUpdatedBy(),
					"updated_at": acct.GetUpdatedAt(),
				},
			})
		}
		fmt.Fprintf(a.stdout, "已保存 %s 的 npm 配置：%s（%s）\n", acct.GetAccount(), acct.GetScope(), acct.GetRegistry())
	case "delete":
		if _, err := cl.DeleteNpmAccount(ctx, req(&apiv1.DeleteNpmAccountRequest{Account: account})); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "account": account, "deleted": true})
		}
		fmt.Fprintln(a.stdout, "已删除", account, "的 npm 配置")
	default:
		resp, err := cl.ListNpmAccounts(ctx, req(&apiv1.ListNpmAccountsRequest{}))
		if err != nil {
			return err
		}
		if a.jsonOutput {
			items := make([]map[string]any, 0, len(resp.Msg.Accounts))
			for _, acct := range resp.Msg.Accounts {
				items = append(items, map[string]any{
					"account":    acct.Account,
					"scope":      acct.Scope,
					"registry":   acct.Registry,
					"updated_by": acct.UpdatedBy,
					"updated_at": acct.UpdatedAt,
				})
			}
			return a.writeJSON(map[string]any{"ok": true, "accounts": items})
		}
		rows := make([][]string, 0, len(resp.Msg.Accounts))
		for _, acct := range resp.Msg.Accounts {
			rows = append(rows, []string{acct.Account, acct.Scope, acct.Registry, acct.UpdatedBy, time.Unix(acct.UpdatedAt, 0).Format("2006-01-02 15:04")})
		}
		a.table("账号\tscope\tregistry\t更新者\t更新时间", rows)
	}
	return nil
}
