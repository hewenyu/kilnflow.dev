package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const dockerUsage = `用法：kiln docker <子命令> [参数] [--json]

  list [--account A]                        列出账号级 Docker Hub 连接状态与推送验证结果（别名 status）
  set --account A --username U --namespace NS [--ref P ...] [--keep-token]
                                            保存 Docker Hub 连接（token 仅从标准输入读取；编辑传 --keep-token 或空输入保旧）
  delete --account A                        删除账号的 Docker Hub 连接字段（保留 docker-release environment）
`

type dockerPublishJSON struct {
	Image   string `json:"image"`
	Version string `json:"version"`
	At      int64  `json:"at"`
}

type dockerConnectionJSON struct {
	Account        string             `json:"account"`
	Environment    string             `json:"environment"`
	Username       string             `json:"username"`
	Namespace      string             `json:"namespace"`
	TokenSet       bool               `json:"token_set"`
	TokenUpdatedAt int64              `json:"token_updated_at"`
	TokenUpdatedBy string             `json:"token_updated_by"`
	ExtraCount     int32              `json:"extra_count"`
	Status         string             `json:"status"`
	Missing        []string           `json:"missing"`
	RefPolicy      []string           `json:"ref_policy"`
	Verified       *dockerPublishJSON `json:"verified,omitempty"`
}

func toDockerConnectionJSON(c *apiv1.DockerConnection) dockerConnectionJSON {
	if c == nil {
		return dockerConnectionJSON{Missing: []string{}, RefPolicy: []string{}}
	}
	out := dockerConnectionJSON{
		Account:        c.Account,
		Environment:    c.Environment,
		Username:       c.Username,
		Namespace:      c.Namespace,
		TokenSet:       c.TokenSet,
		TokenUpdatedAt: c.TokenUpdatedAt,
		TokenUpdatedBy: c.TokenUpdatedBy,
		ExtraCount:     c.ExtraCount,
		Status:         c.Status,
		Missing:        nonNilSlice(c.Missing),
		RefPolicy:      nonNilSlice(c.RefPolicy),
	}
	if c.Verified != nil {
		out.Verified = &dockerPublishJSON{
			Image:   c.Verified.Image,
			Version: c.Verified.Version,
			At:      c.Verified.At,
		}
	}
	return out
}

func (a *app) dockerCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, dockerUsage)
		return nil
	case "", "list", "status":
		return a.dockerList(ctx, rest)
	case "set":
		return a.dockerSet(ctx, rest)
	case "delete":
		return a.dockerDelete(ctx, rest)
	default:
		return usageErrorf("未知的子命令 docker %s\n%s", sub, dockerUsage)
	}
}

func (a *app) dockerList(ctx context.Context, args []string) error {
	fs := newFlags("docker list")
	account := fs.String("account", "", "按账号筛选（可选）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "docker list [--account A]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListDockerConnections(ctx, req(&apiv1.ListDockerConnectionsRequest{Account: *account}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		items := make([]dockerConnectionJSON, 0, len(resp.Msg.Connections))
		for _, c := range resp.Msg.Connections {
			items = append(items, toDockerConnectionJSON(c))
		}
		return a.writeJSON(map[string]any{"ok": true, "connections": items})
	}
	rows := make([][]string, 0, len(resp.Msg.Connections))
	for _, c := range resp.Msg.Connections {
		tok := "未设置"
		if c.TokenSet {
			tok = "已设置"
			if c.TokenUpdatedAt != 0 {
				tok += "（" + time.Unix(c.TokenUpdatedAt, 0).Format("2006-01-02 15:04") + "）"
			}
		}
		verified := "-"
		if c.Verified != nil {
			verified = fmt.Sprintf("%s:%s（%s）", c.Verified.Image, c.Verified.Version, ago(c.Verified.At))
		} else if len(c.Missing) > 0 {
			verified = "缺少：" + strings.Join(c.Missing, ",")
		}
		rows = append(rows, []string{
			c.Account, c.Status, dashText(c.Username), dashText(c.Namespace), tok,
			dashText(strings.Join(c.RefPolicy, ",")), verified,
		})
	}
	a.table("账号\t状态\t用户名\t命名空间\t令牌\tref 策略\t验证", rows)
	return nil
}

func (a *app) dockerSet(ctx context.Context, args []string) error {
	const use = "docker set --account A --username U --namespace NS [--ref P ...] [--keep-token]"
	fs := newFlags("docker set")
	account := fs.String("account", "", "账号（GitHub 用户或组织）")
	username := fs.String("username", "", "Docker Hub 用户名")
	namespace := fs.String("namespace", "", "Docker Hub 命名空间（小写）")
	var refs multi
	fs.Var(&refs, "ref", "允许的 ref 策略（仅首次创建 docker-release 时生效，默认 refs/tags/v*，可重复）")
	keepToken := fs.Bool("keep-token", false, "保留已有访问令牌（不读取标准输入）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		// 严禁把 token 写在位置参数中，提示中不回显多余参数
		return usageErrorf("多余的参数：Docker Hub 访问令牌仅从标准输入读取，不要写在命令行参数中；用法：kiln %s", use)
	}
	if *account == "" || *username == "" || *namespace == "" {
		return usageErrorf("用法：kiln %s（token 从标准输入读取）", use)
	}
	var token string
	if !*keepToken {
		if !a.jsonOutput {
			if _, ok := terminalFd(a.stdin); ok {
				fmt.Fprintln(a.stderr, "输入 Docker Hub 访问令牌（编辑已有连接时直接 Ctrl-D 保留原令牌）：")
			}
		}
		b, err := io.ReadAll(io.LimitReader(a.stdin, maxSecretSize+1))
		if err != nil {
			return fmt.Errorf("读取访问令牌：%w", err)
		}
		if len(b) > maxSecretSize {
			return usageErrorf("访问令牌超过 %d 字节", maxSecretSize)
		}
		token = strings.TrimSpace(string(b))
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account:   *account,
		Username:  *username,
		Namespace: *namespace,
		RefPolicy: refs,
		Token:     token,
		KeepToken: *keepToken,
	}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":             true,
			"connection":     toDockerConnectionJSON(m.Connection),
			"env_created":    m.EnvCreated,
			"changed_fields": nonNilSlice(m.ChangedFields),
			"token_kept":     m.TokenKept,
		})
	}
	switch {
	case m.EnvCreated:
		fmt.Fprintf(a.stdout, "已保存 %s 的 Docker Hub 连接，并创建 environment %s\n", m.Connection.GetAccount(), m.Connection.GetEnvironment())
	case len(m.ChangedFields) == 0:
		fmt.Fprintf(a.stdout, "%s 的 Docker Hub 连接未发生变化\n", m.Connection.GetAccount())
	case m.TokenKept:
		fmt.Fprintf(a.stdout, "已更新 %s 的 Docker Hub 连接（%s），访问令牌保持不变\n", m.Connection.GetAccount(), strings.Join(m.ChangedFields, ", "))
	default:
		fmt.Fprintf(a.stdout, "已保存 %s 的 Docker Hub 连接（%s）\n", m.Connection.GetAccount(), strings.Join(m.ChangedFields, ", "))
	}
	return nil
}

func (a *app) dockerDelete(ctx context.Context, args []string) error {
	const use = "docker delete --account A"
	fs := newFlags("docker delete")
	account := fs.String("account", "", "账号（GitHub 用户或组织）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, use); err != nil {
		return err
	}
	if *account == "" {
		return usageErrorf("用法：kiln %s", use)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.DeleteDockerConnection(ctx, req(&apiv1.DeleteDockerConnectionRequest{Account: *account}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":          true,
			"account":     resp.Msg.Account,
			"environment": resp.Msg.Environment,
		})
	}
	fmt.Fprintf(a.stdout, "已删除 %s 的 Docker Hub 连接（保留 environment %s）\n", resp.Msg.Account, resp.Msg.Environment)
	return nil
}
