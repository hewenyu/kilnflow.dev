package admin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// Docker Hub 连接（DEPLOY #7.1）：每个账号一份，存放在账号级 environment DockerEnvName 中的两个变量和一个 secret。
// Dashboard 与 CLI 把它当成一个"连接"整体查询、保存和删除：全部写入在一个事务中完成，中途失败不会留下半套配置。

const (
	// DockerEnvName 是存放 Docker Hub 连接的账号级 environment。
	DockerEnvName = "docker-release"
	// DockerDefaultRef 是新建 docker-release 时默认的 ref 策略。
	DockerDefaultRef = "refs/tags/v*"
	// DockerUserVar、DockerNamespaceVar 是 Docker Hub 用户名和镜像命名空间的变量。
	DockerUserVar      = "DOCKERHUB_USERNAME"
	DockerNamespaceVar = "DOCKERHUB_NAMESPACE"
	// DockerTokenSecret 是访问令牌的 secret。
	DockerTokenSecret = "DOCKERHUB_TOKEN" //nolint:gosec // secret 的名称，不是凭据

	// DockerFieldUser、DockerFieldNamespace、DockerFieldToken 是连接字段标识（Missing 列表中的键）。
	DockerFieldUser      = "username"
	DockerFieldNamespace = "namespace"
	DockerFieldToken     = "token"

	// DockerStatusUnconfigured 等表示 Docker Hub 连接的当前状态。
	DockerStatusUnconfigured = "unconfigured"
	DockerStatusIncomplete   = "incomplete"
	DockerStatusSaved        = "saved"
	DockerStatusVerified     = "verified"
)

// DockerNamespaceRe 是 Docker Hub 命名空间（用户名或组织名）的格式：镜像名要求小写。
var DockerNamespaceRe = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)

var dockerFields = []string{DockerFieldUser, DockerFieldNamespace, DockerFieldToken}

// DockerPublish 是最近一次用当前这套配置成功推送的镜像。
type DockerPublish struct {
	Image   string
	Version string
	At      time.Time
}

// DockerConnectionStatus 是一个账号的 Docker Hub 连接状态（不含令牌原文）。
type DockerConnectionStatus struct {
	Account     string
	Environment *apiv1.Environment
	Username    string
	Namespace   string
	Token       *store.SecretMeta
	Extra       int
	Verified    *DockerPublish
	Status      string
	Missing     []string
}

// SaveDockerResult 是一次通过管理接口保存 Docker Hub 连接的结果。
type SaveDockerResult struct {
	Connection    *DockerConnectionStatus
	EnvCreated    bool
	ChangedFields []string
	TokenKept     bool
}

// DockerConnection 是一次保存 Docker Hub 连接要写入的内容。只写入有变化的部分。
type DockerConnection struct {
	Account string
	// Environment 是已有的连接 environment 的名称（大小写以保存的为准）；为空表示还没有，按 RefPolicy 新建 DockerEnvName。
	Environment string
	RefPolicy   []string
	// Username、Namespace 为 nil 表示不修改。
	Username, Namespace *string
	// Token 为空表示不修改访问令牌。
	Token string
}

// InstalledAccounts 返回所有未删除的 GitHub App 安装账号登录名（排序去重）。
func (s *Service) InstalledAccounts(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT account_login FROM installations WHERE NOT deleted ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Service) resolveInstalledAccount(ctx context.Context, name string) (string, error) {
	accounts, err := s.InstalledAccounts(ctx)
	if err != nil {
		return "", err
	}
	for _, a := range accounts {
		if strings.EqualFold(a, name) {
			return a, nil
		}
	}
	return "", notFound("没有已安装 App 的账号 %s", name)
}

// DockerConnectionStatus 读取账号的 Docker Hub 连接状态与推送验证结果。
func (s *Service) DockerConnectionStatus(ctx context.Context, account string) (*DockerConnectionStatus, error) {
	v := &DockerConnectionStatus{Account: account, Status: DockerStatusUnconfigured}
	envs, err := s.ListEnvironments(ctx, account)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		if e.Repo == "" && strings.EqualFold(e.Name, DockerEnvName) {
			v.Environment = e
			break
		}
	}
	if v.Environment == nil {
		v.Missing = slices.Clone(dockerFields)
		return v, nil
	}
	ref, err := store.ResolveScope(ctx, s.db, account, "", v.Environment.Name)
	if err != nil {
		return nil, err
	}
	vars, err := store.ListVariables(ctx, s.db, ref)
	if err != nil {
		return nil, err
	}
	for _, x := range vars {
		switch x.Name {
		case DockerUserVar:
			v.Username = x.Value
		case DockerNamespaceVar:
			v.Namespace = x.Value
		default:
			v.Extra++
		}
	}
	secrets, err := store.ListSecretMeta(ctx, s.db, ref)
	if err != nil {
		return nil, err
	}
	for i := range secrets {
		if secrets[i].Name == DockerTokenSecret {
			v.Token = &secrets[i]
		} else {
			v.Extra++
		}
	}
	for _, m := range []struct {
		missing bool
		label   string
	}{{v.Username == "", DockerFieldUser}, {v.Namespace == "", DockerFieldNamespace}, {v.Token == nil, DockerFieldToken}} {
		if m.missing {
			v.Missing = append(v.Missing, m.label)
		}
	}
	switch {
	case len(v.Missing) == len(dockerFields):
		return v, nil
	case len(v.Missing) > 0:
		v.Status = DockerStatusIncomplete
		return v, nil
	}
	v.Status = DockerStatusSaved
	if v.Verified, err = s.dockerVerified(ctx, v); err != nil {
		return nil, err
	}
	if v.Verified != nil {
		v.Status = DockerStatusVerified
	}
	return v, nil
}

// dockerVerified 核对最近一次用当前凭据成功推送到 docker.io/<namespace>/ 的记录（password_secret_version、username、命名空间三项一致）。
func (s *Service) dockerVerified(ctx context.Context, v *DockerConnectionStatus) (*DockerPublish, error) {
	var p DockerPublish
	err := s.db.QueryRow(ctx, `SELECT name, version, updated_at FROM image_publishes
		WHERE password_secret_version=$1 AND username=$2 AND starts_with(lower(name), 'docker.io/'||lower($3)||'/')
		ORDER BY updated_at DESC LIMIT 1`, v.Token.Version, v.Username, v.Namespace).Scan(&p.Image, &p.Version, &p.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListDockerConnections 返回全部或指定已安装账号的 Docker Hub 连接状态。
func (s *Service) ListDockerConnections(ctx context.Context, account string) ([]*DockerConnectionStatus, error) {
	account = strings.TrimSpace(account)
	var accounts []string
	if account != "" {
		resolved, err := s.resolveInstalledAccount(ctx, account)
		if err != nil {
			return nil, err
		}
		accounts = []string{resolved}
	} else {
		var err error
		if accounts, err = s.InstalledAccounts(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]*DockerConnectionStatus, 0, len(accounts))
	for _, acc := range accounts {
		v, err := s.DockerConnectionStatus(ctx, acc)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func validateDockerInput(username, namespace string) error {
	switch {
	case username == "":
		return invalid(errors.New("用户名不能为空"))
	case strings.ContainsAny(username, " \t/:@"):
		return invalid(fmt.Errorf("用户名 %q 不能包含空白、/、: 或 @", username))
	case namespace == "":
		return invalid(errors.New("命名空间不能为空"))
	case !DockerNamespaceRe.MatchString(namespace):
		return invalid(fmt.Errorf("命名空间 %q 只能包含小写字母、数字和 . _ -，且须以字母或数字开头和结尾", namespace))
	}
	return nil
}

// UpsertDockerConnection 校验并保存账号的 Docker Hub 连接（支持保旧令牌与自动创建 docker-release）。
func (s *Service) UpsertDockerConnection(ctx context.Context, req *apiv1.SaveDockerConnectionRequest, actor string) (*SaveDockerResult, error) {
	accountInput := strings.TrimSpace(req.GetAccount())
	if accountInput == "" {
		return nil, invalid(errors.New("需要指定账号（--account）"))
	}
	account, err := s.resolveInstalledAccount(ctx, accountInput)
	if err != nil {
		return nil, err
	}
	username := strings.TrimSpace(req.GetUsername())
	namespace := strings.TrimSpace(req.GetNamespace())
	if err := validateDockerInput(username, namespace); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(req.GetToken())
	if req.GetKeepToken() && token != "" {
		return nil, invalid(errors.New("不能同时指定 --keep-token 和新的访问令牌"))
	}
	cur, err := s.DockerConnectionStatus(ctx, account)
	if err != nil {
		return nil, err
	}
	if token == "" && cur.Token == nil {
		return nil, invalid(errors.New("访问令牌不能为空（从标准输入读取）"))
	}
	c := &DockerConnection{Account: account, Token: token}
	envCreated := cur.Environment == nil
	refs := make([]string, 0, len(req.GetRefPolicy()))
	for _, r := range req.GetRefPolicy() {
		if r = strings.TrimSpace(r); r != "" {
			refs = append(refs, r)
		}
	}
	if envCreated {
		if len(refs) == 0 {
			refs = []string{DockerDefaultRef}
		}
		c.RefPolicy = refs
	} else {
		if len(refs) > 0 && !slices.Equal(refs, cur.Environment.RefPolicy) {
			return nil, invalid(fmt.Errorf("environment %s 已存在，不能通过保存 Docker Hub 连接修改 ref 策略；请运行 kiln env set %s --account %s --ref ... 修改",
				cur.Environment.Name, cur.Environment.Name, account))
		}
		c.Environment = cur.Environment.Name
	}
	var changed []string
	if username != cur.Username {
		c.Username = &username
		changed = append(changed, DockerUserVar)
	}
	if namespace != cur.Namespace {
		c.Namespace = &namespace
		changed = append(changed, DockerNamespaceVar)
	}
	if token != "" {
		changed = append(changed, DockerTokenSecret)
	}
	if envCreated || len(changed) > 0 {
		if err := s.SaveDockerConnection(ctx, c, actor); err != nil {
			return nil, rpcError(connect.CodeInvalidArgument, err)
		}
	}
	updated, err := s.DockerConnectionStatus(ctx, account)
	if err != nil {
		return nil, err
	}
	return &SaveDockerResult{
		Connection:    updated,
		EnvCreated:    envCreated,
		ChangedFields: changed,
		TokenKept:     token == "" && cur.Token != nil,
	}, nil
}

// SaveDockerConnection 在一个事务中保存账号的 Docker Hub 连接：连接 environment 不存在时先创建，
// 再写入要修改的用户名、命名空间和访问令牌。配置变更和审计与分别调用 UpsertEnvironment、SetVariable、SetSecret 相同。
func (s *Service) SaveDockerConnection(ctx context.Context, c *DockerConnection, actor string) error {
	env := c.Environment
	var create *apiv1.Environment
	if env == "" {
		env = DockerEnvName
		create = &apiv1.Environment{Name: DockerEnvName, Account: c.Account, RefPolicy: c.RefPolicy}
		if err := validEnvironment(create); err != nil {
			return err
		}
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if create != nil {
			if err := upsertEnvironmentTx(ctx, tx, create, actor); err != nil {
				return fmt.Errorf("创建 environment %s：%w", DockerEnvName, err)
			}
		}
		ref, err := store.ResolveScope(ctx, tx, c.Account, "", env)
		if err != nil {
			return err
		}
		for _, v := range []struct {
			name  string
			value *string
		}{{DockerUserVar, c.Username}, {DockerNamespaceVar, c.Namespace}} {
			if v.value == nil {
				continue
			}
			if err := setVariableTx(ctx, tx, ref, v.name, *v.value, actor); err != nil {
				return fmt.Errorf("保存变量 %s：%w", v.name, err)
			}
		}
		if c.Token != "" {
			if err := s.setSecretTx(ctx, tx, ref, DockerTokenSecret, c.Token, actor); err != nil {
				return fmt.Errorf("保存访问令牌：%w", err)
			}
		}
		return nil
	})
}

// DeleteDockerConnection 在一个事务中删除账号的 Docker Hub 连接（用户名、命名空间和访问令牌），
// 保留连接 environment env 及其 ref 策略和其他变量、secret。
func (s *Service) DeleteDockerConnection(ctx context.Context, account, env, actor string) error {
	return s.inScope(ctx, &apiv1.Scope{Account: account, Environment: env}, func(tx pgx.Tx, ref *store.ScopeRef) error {
		for _, name := range []string{DockerUserVar, DockerNamespaceVar} {
			if err := deleteVariableTx(ctx, tx, ref, name, actor); err != nil {
				return err
			}
		}
		return deleteSecretTx(ctx, tx, ref, DockerTokenSecret, actor)
	})
}

func toAPIDockerConnection(v *DockerConnectionStatus) *apiv1.DockerConnection {
	if v == nil {
		return nil
	}
	out := &apiv1.DockerConnection{
		Account:    v.Account,
		Username:   v.Username,
		Namespace:  v.Namespace,
		ExtraCount: clampInt32(v.Extra),
		Status:     v.Status,
		Missing:    slices.Clone(v.Missing),
	}
	if v.Environment != nil {
		out.Environment = v.Environment.Name
		out.RefPolicy = slices.Clone(v.Environment.RefPolicy)
	}
	if v.Token != nil {
		out.TokenSet = true
		out.TokenUpdatedAt = v.Token.UpdatedAt.Round(time.Second).Unix()
		out.TokenUpdatedBy = v.Token.UpdatedBy
	}
	if v.Verified != nil {
		out.Verified = &apiv1.DockerPublishInfo{
			Image:   v.Verified.Image,
			Version: v.Verified.Version,
			At:      v.Verified.At.Unix(),
		}
	}
	return out
}

func (a *rpcAPI) ListDockerConnections(ctx context.Context, req *connect.Request[apiv1.ListDockerConnectionsRequest]) (*connect.Response[apiv1.ListDockerConnectionsResponse], error) {
	list, err := a.s.ListDockerConnections(ctx, req.Msg.Account)
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.DockerConnection, 0, len(list))
	for _, item := range list {
		out = append(out, toAPIDockerConnection(item))
	}
	return connect.NewResponse(&apiv1.ListDockerConnectionsResponse{Connections: out}), nil
}

func (a *rpcAPI) SaveDockerConnection(ctx context.Context, req *connect.Request[apiv1.SaveDockerConnectionRequest]) (*connect.Response[apiv1.SaveDockerConnectionResponse], error) {
	res, err := a.s.UpsertDockerConnection(ctx, req.Msg, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SaveDockerConnectionResponse{
		Connection:    toAPIDockerConnection(res.Connection),
		EnvCreated:    res.EnvCreated,
		ChangedFields: res.ChangedFields,
		TokenKept:     res.TokenKept,
	}), nil
}

func (a *rpcAPI) DeleteDockerConnection(ctx context.Context, req *connect.Request[apiv1.DeleteDockerConnectionRequest]) (*connect.Response[apiv1.DeleteDockerConnectionResponse], error) {
	accountInput := strings.TrimSpace(req.Msg.Account)
	if accountInput == "" {
		return nil, invalid(errors.New("需要指定账号（--account）"))
	}
	account, err := a.s.resolveInstalledAccount(ctx, accountInput)
	if err != nil {
		return nil, err
	}
	cur, err := a.s.DockerConnectionStatus(ctx, account)
	if err != nil {
		return nil, err
	}
	if cur.Environment == nil {
		return nil, notFound("账号 %s 没有 Docker Hub 连接", account)
	}
	if err := a.s.DeleteDockerConnection(ctx, account, cur.Environment.Name, rpcActor(ctx)); err != nil {
		return nil, rpcError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&apiv1.DeleteDockerConnectionResponse{
		Account:     account,
		Environment: cur.Environment.Name,
	}), nil
}
