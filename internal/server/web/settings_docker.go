package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// Docker Hub 连接（DEPLOY #7.1）：每个账号一份，存放在账号级 environment docker-release 中的两个变量和一个 secret。
// 状态查询、凭据推送验证、保存与删除统一由 admin.Service 完成，本文件只做 Dashboard 表单与展示适配。

const (
	dockerDefaultRef = admin.DockerDefaultRef

	dockerFieldUser  = admin.DockerFieldUser
	dockerFieldNS    = admin.DockerFieldNamespace
	dockerFieldToken = admin.DockerFieldToken

	dockerUnconfigured = admin.DockerStatusUnconfigured
	dockerIncomplete   = admin.DockerStatusIncomplete
	dockerSaved        = admin.DockerStatusSaved
	dockerVerified     = admin.DockerStatusVerified
)

// dockerPublish 是最近一次用当前这套配置成功推送的镜像。
type dockerPublish struct {
	Image, Version string
	At             time.Time
}

// dockerView 是一个账号的 Docker Hub 连接。
type dockerView struct {
	Account string
	// Env 是账号级 environment docker-release（不存在时为 nil）。
	Env                 *envView
	Username, Namespace string
	// Token 是访问令牌的元数据（没有设置时为 nil），从不包含令牌本身。
	Token *store.SecretMeta
	// Extra 是 docker-release 中除连接字段外的变量和 secret 数（在 environment 页面管理）。
	Extra    int
	Verified *dockerPublish
	Status   string
	// Missing 是缺少的字段（dockerFields 中的键）。
	Missing []string
}

// URL 返回连接编辑页的地址。
func (v *dockerView) URL() string { return dockerURL(v.Account) }

func dockerURL(account string) string { return "/settings/docker?account=" + url.QueryEscape(account) }

// dockerStatus 通过 admin.Service 读取账号的 Docker Hub 连接状态。
func (d *Dashboard) dockerStatus(ctx context.Context, account string) (*dockerView, error) {
	st, err := d.admin.DockerConnectionStatus(ctx, account)
	if err != nil {
		return nil, err
	}
	v := &dockerView{
		Account:   st.Account,
		Username:  st.Username,
		Namespace: st.Namespace,
		Token:     st.Token,
		Extra:     st.Extra,
		Status:    st.Status,
		Missing:   st.Missing,
	}
	if st.Environment != nil {
		envs, err := d.admin.ListEnvironments(ctx, account)
		if err != nil {
			return nil, err
		}
		for _, e := range envViews(envs) {
			if e.Docker {
				v.Env = &e
				break
			}
		}
	}
	if st.Verified != nil {
		v.Verified = &dockerPublish{Image: st.Verified.Image, Version: st.Verified.Version, At: st.Verified.At}
	}
	return v, nil
}

// dockerPage 是 Docker Hub 连接编辑页的数据。
type dockerPage struct {
	settingsBase
	Docker *dockerView
	Form   *formState
	// DefaultRef 是新建 docker-release 时默认的 ref 策略。
	DefaultRef string
}

func (d *Dashboard) pageDocker(w http.ResponseWriter, r *http.Request, _ *session) {
	ctx := r.Context()
	account, err := d.findAccount(ctx, strings.TrimSpace(r.URL.Query().Get("account")))
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if account == "" {
		d.flashMsg(w, r, "/settings", message(msgConnEnterFromCard))
		return
	}
	v, err := d.dockerStatus(ctx, account)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	f := newForm()
	f.Values[dockerFieldUser], f.Values[dockerFieldNS], f.Values["ref_policy"] = v.Username, v.Namespace, dockerDefaultRef
	d.renderDocker(w, r, v, f, http.StatusOK)
}

func (d *Dashboard) renderDocker(w http.ResponseWriter, r *http.Request, v *dockerView, f *formState, status int) {
	p := &dockerPage{Section: sectionConn, Docker: v, Form: f, DefaultRef: dockerDefaultRef}
	d.renderPage(w, r, "settings_docker", message(msgSetTitleDocker, strArg(argAccount, v.Account)), p, status)
}

// readDockerForm 读取并校验 Docker Hub 连接表单。令牌只返回，不写入表单状态。
func readDockerForm(r *http.Request, v *dockerView) (f *formState, token string) {
	f = newForm()
	for _, k := range []string{dockerFieldUser, dockerFieldNS, "ref_policy"} {
		f.Values[k] = strings.TrimSpace(r.PostFormValue(k))
	}
	token = strings.TrimSpace(r.PostFormValue(dockerFieldToken))
	switch user := f.Values[dockerFieldUser]; {
	case user == "":
		f.failText(dockerFieldUser, message(msgDockerErrUserEmpty))
	case strings.ContainsAny(user, " \t/:@"):
		f.failText(dockerFieldUser, message(msgDockerErrUserInvalid))
	}
	switch ns := f.Values[dockerFieldNS]; {
	case ns == "":
		f.failText(dockerFieldNS, message(msgDockerErrNSEmpty))
	case !admin.DockerNamespaceRe.MatchString(ns):
		f.failText(dockerFieldNS, message(msgDockerErrNSInvalid))
	}
	switch {
	case token == "" && v.Token == nil:
		f.failText(dockerFieldToken, message(msgDockerErrTokenRequired))
	case token != "" && f.Failed():
		f.failText(dockerFieldToken, message(msgDockerErrTokenNotKept))
	}
	return f, token
}

// postDocker 保存账号的 Docker Hub 连接：docker-release 不存在时按表单中的 ref 策略创建（已存在时不改动它的 ref 策略），
// 只写入有变化的用户名和命名空间；令牌非空时替换，为空时保持原值。只保存配置，不访问 Docker Hub。
func (d *Dashboard) postDocker(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	account, err := d.findAccount(ctx, strings.TrimSpace(r.PostFormValue("account")))
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if account == "" {
		d.flashMsg(w, r, "/settings", message(msgConnNotSaved))
		return
	}
	v, err := d.dockerStatus(ctx, account)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	f, token := readDockerForm(r, v)
	var msg uiText
	if !f.Failed() {
		if msg, err = d.saveDocker(ctx, v, f, token, se.Login); err != nil {
			f.failText(formGeneral, d.settingsFormFailure(r, err, msgDockerSaveFailed))
		}
	}
	if f.Failed() {
		d.renderDocker(w, r, v, f, http.StatusUnprocessableEntity)
		return
	}
	d.flashMsg(w, r, dockerURL(account), msg)
}

// saveDocker 写入 Docker Hub 连接（一个事务），返回给用户的提示：修改了哪些字段（变量和 secret 的名称，原样显示）、
// 访问令牌是否保持不变；首次保存时说明创建了 environment 和它的 ref 策略。
func (d *Dashboard) saveDocker(ctx context.Context, v *dockerView, f *formState, token, actor string) (uiText, error) {
	c := &admin.DockerConnection{Account: v.Account, Token: token}
	if v.Env == nil {
		c.RefPolicy = splitList(f.Values["ref_policy"])
		if len(c.RefPolicy) == 0 {
			c.RefPolicy = []string{dockerDefaultRef}
		}
	} else {
		c.Environment = v.Env.Name
	}
	var changed []string
	if user := f.Values[dockerFieldUser]; user != v.Username {
		c.Username = &user
		changed = append(changed, admin.DockerUserVar)
	}
	if ns := f.Values[dockerFieldNS]; ns != v.Namespace {
		c.Namespace = &ns
		changed = append(changed, admin.DockerNamespaceVar)
	}
	if token != "" {
		changed = append(changed, admin.DockerTokenSecret)
	}
	if err := d.admin.SaveDockerConnection(ctx, c, actor); err != nil {
		return uiText{}, err
	}
	fields := strArg(argFields, strings.Join(changed, listSep))
	switch {
	case v.Env == nil:
		return message(msgDockerSavedCreated, strArg(argEnv, admin.DockerEnvName), strArg(argRefs, strings.Join(c.RefPolicy, listSep))), nil
	case len(changed) == 0:
		return message(msgDockerUnchanged), nil
	case token == "" && v.Token != nil:
		return message(msgDockerSavedTokenKept, fields), nil
	}
	return message(msgDockerSaved, fields), nil
}

// postDockerDelete 删除账号的 Docker Hub 连接（用户名、命名空间和访问令牌，一个事务），保留 environment docker-release
// 及其保护规则和其他变量、secret。需要勾选确认。
func (d *Dashboard) postDockerDelete(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	account, err := d.findAccount(ctx, strings.TrimSpace(r.PostFormValue("account")))
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if account == "" {
		d.flashMsg(w, r, "/settings", message(msgConnAccountMissing))
		return
	}
	if r.PostFormValue("confirm") != "1" {
		d.flashMsg(w, r, dockerURL(account), message(msgDockerDeleteUnconfirmed))
		return
	}
	v, err := d.dockerStatus(ctx, account)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if v.Env == nil {
		d.flashMsg(w, r, "/settings", message(msgDockerDeleteNothing))
		return
	}
	if err := d.admin.DeleteDockerConnection(ctx, account, v.Env.Name, se.Login); err != nil {
		d.flashMsg(w, r, dockerURL(account), d.settingsFailureFlash(r, err, msgDockerDeleteFailed, msgDockerDeleteFailedRef, strArg(argAccount, account)))
		return
	}
	d.flashMsg(w, r, "/settings", message(msgDockerDeleted, strArg(argAccount, account), strArg(argEnv, v.Env.Name)))
}
