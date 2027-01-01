package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const cloudProviderUsage = `用法：kiln cloud provider <子命令> [参数] [--json]

  list                                      列出全部云账号
  get ID|NAME                               查看云账号详情
  create --name NAME --project-id PROJECT [...]
                                            创建云账号（凭据通过 stdin 或 --credentials-file 读取）
  update ID|NAME [...]                      更新云账号（不传 --credentials-file 保留原凭据）
  rotate-credentials ID|NAME [--credentials-file PATH|-]
                                            轮换云账号凭据
  enable ID|NAME                            启用云账号
  disable ID|NAME                           停用云账号
  test ID|NAME                              执行只读连通性诊断
  delete ID|NAME                            删除云账号
`

func (a *app) cloudProviderCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud provider 子命令",
				Candidates: []string{"list", "get", "create", "update", "rotate-credentials", "enable", "disable", "test", "delete"},
				NextSteps:  []string{"运行 kiln cloud provider --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudProviderUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudProviderUsage)
		return nil
	}
	switch sub {
	case "list":
		return a.cloudProviderList(ctx, rest)
	case "get":
		return a.cloudProviderGet(ctx, rest)
	case "create":
		return a.cloudProviderCreate(ctx, rest)
	case "update":
		return a.cloudProviderUpdate(ctx, rest)
	case "rotate-credentials":
		return a.cloudProviderRotateCredentials(ctx, rest)
	case "enable":
		return a.cloudProviderSetEnabled(ctx, rest, true)
	case "disable":
		return a.cloudProviderSetEnabled(ctx, rest, false)
	case "test":
		return a.cloudProviderTest(ctx, rest)
	case "delete":
		return a.cloudProviderDelete(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud provider 子命令 %q", sub),
			Candidates: []string{"list", "get", "create", "update", "rotate-credentials", "enable", "disable", "test", "delete"},
			NextSteps:  []string{"运行 kiln cloud provider --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func formatProviderDiskBudget(p *apiv1.CloudProvider) string {
	if p.MaxIdleCacheDisks == nil {
		return fmt.Sprintf("默认(%d)", p.MaxInstances)
	}
	return strconv.FormatInt(int64(*p.MaxIdleCacheDisks), 10)
}

func parseMaxIdleCacheDisksFlag(raw string) (val *int32, clearBudget bool, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "default", "auto":
		return nil, true, nil
	}
	n, perr := strconv.ParseInt(s, 10, 32)
	if perr != nil || n < 0 {
		return nil, false, usageErrorf("--max-idle-cache-disks 必须是不少于 0 的整数，或 default/auto：%q", raw)
	}
	v := int32(n)
	return &v, false, nil
}

func (a *app) cloudProviderList(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider list")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud provider list"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListCloudProviders(ctx, req(&apiv1.ListCloudProvidersRequest{}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		list := make([]cloudProviderJSON, 0, len(resp.Msg.Providers))
		for _, p := range resp.Msg.Providers {
			list = append(list, toProviderJSON(p))
		}
		return a.writeJSON(map[string]any{"ok": true, "providers": list})
	}
	rows := make([][]string, 0, len(resp.Msg.Providers))
	for _, p := range resp.Msg.Providers {
		rows = append(rows, []string{
			strconv.FormatInt(p.Id, 10),
			p.Name,
			p.Kind,
			boolText(p.Enabled, "启用", "停用"),
			strconv.FormatInt(int64(p.MaxInstances), 10),
			fmt.Sprintf("%d/%s", p.IdleCacheDisks, formatProviderDiskBudget(p)),
			p.ProjectId,
			p.CredentialsHint,
			ago(p.LastCheckedAt),
			truncate(p.LastError, 48),
		})
	}
	a.table("ID\t名称\t厂商\t状态\t上限\t空闲盘/预算\t项目\t凭据提示\t最近检查\t最近错误", rows)
	return nil
}

func (a *app) cloudProviderGet(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider get")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud provider get ID|NAME"); err != nil {
		return err
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetCloudProvider(ctx, req(&apiv1.GetCloudProviderRequest{Id: id, Name: name}))
	if err != nil {
		return err
	}
	p := resp.Msg.Provider
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "provider": toProviderJSON(p)})
	}
	fmt.Fprintf(a.stdout, "ID：%d\n名称：%s\n厂商：%s\n认证模式：%s\n状态：%s\n实例上限：%d\n空闲盘/预算：%d / %s\n项目 ID：%s\n网络：%s\n子网：%s\n集群标签：%s\nVM 服务账号：%s\n",
		p.Id, p.Name, p.Kind, p.AuthMode, boolText(p.Enabled, "启用", "停用"), p.MaxInstances,
		p.IdleCacheDisks, formatProviderDiskBudget(p),
		p.ProjectId, p.Network, p.Subnetwork, p.ClusterTag, p.VmServiceAccountEmail)
	if p.AuthMode == "wif_oidc" {
		fmt.Fprintf(a.stdout, "WIF Audience：%s\n控制面服务账号：%s\nWIF Subject：%s\n",
			p.WifAudience, p.ImpersonateServiceAccount, p.WifSubject)
	}
	fmt.Fprintf(a.stdout, "凭据：%s（%s）\n最近检查：%s\n最近错误：%s\n",
		boolText(p.HasCredentials, "已配置", "无密钥"), p.CredentialsHint, ago(p.LastCheckedAt), p.LastError)
	return nil
}

func extractConnectionReportDetail(err error) *apiv1.CloudConnectionReport {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return nil
	}
	for _, d := range ce.Details() {
		v, verr := d.Value()
		if verr != nil {
			continue
		}
		if rep, ok := v.(*apiv1.CloudConnectionReport); ok {
			return rep
		}
	}
	return nil
}

func (a *app) printConnectionReport(rep *apiv1.CloudConnectionReport) {
	if rep == nil {
		return
	}
	if rep.AuthMode != "" || rep.Identity != "" {
		fmt.Fprintf(a.stdout, "认证模式：%s  身份：%s\n", rep.AuthMode, rep.Identity)
	}
	rows := make([][]string, 0, len(rep.Checks))
	for _, c := range rep.Checks {
		rows = append(rows, []string{c.Name, c.Status, c.Message})
	}
	if len(rows) > 0 {
		a.table("检查项\t状态\t说明", rows)
	}
	if len(rep.Verified) > 0 {
		fmt.Fprintf(a.stdout, "已验证能力：%s\n", strings.Join(rep.Verified, ", "))
	}
	if len(rep.Unverified) > 0 {
		fmt.Fprintf(a.stdout, "未验证能力：%s\n", strings.Join(rep.Unverified, ", "))
	}
}

func (a *app) handleProviderWriteError(err error) error {
	rep := extractConnectionReportDetail(err)
	if rep == nil {
		return err
	}
	msg := err.Error()
	if rep.ErrorMessage != "" {
		msg = rep.ErrorMessage
	}
	if a.jsonOutput {
		return &cliError{
			Code:      "connection_test_failed",
			Message:   msg,
			NextSteps: []string{"根据诊断报告修复配置、OIDC 信任或 IAM 权限后重试"},
			Details:   map[string]any{"report": toReportJSON(rep)},
			ExitCode:  exitError,
		}
	}
	a.printConnectionReport(rep)
	return &cliError{Code: "connection_test_failed", Message: msg, ExitCode: exitError}
}

func validateCLIAuthMode(mode string) error {
	switch mode {
	case "", "service_account_key", "wif_oidc":
		return nil
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("不支持的 --auth-mode %q", mode),
			Candidates: []string{"service_account_key", "wif_oidc"},
			NextSteps:  []string{"请使用 --auth-mode service_account_key 或 --auth-mode wif_oidc"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) cloudProviderCreate(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider create")
	name := fs.String("name", "", "云账号名称（必填）")
	kind := fs.String("kind", "gcp", "云厂商类型（默认 gcp）")
	projectID := fs.String("project-id", "", "GCP 项目 ID")
	network := fs.String("network", "", "VPC 网络（可选）")
	subnetwork := fs.String("subnetwork", "", "子网（可选，推荐 regions/<region>/subnetworks/<name>）")
	clusterTag := fs.String("cluster-tag", "", "集群隔离标签（可选）")
	vmSA := fs.String("vm-service-account", "", "临时 VM 运行服务账号（可选，默认空，严禁混用控制面 SA）")
	authMode := fs.String("auth-mode", "", "认证模式：service_account_key（默认）或 wif_oidc")
	wifAudience := fs.String("wif-audience", "", "GCP WIF Provider 完整 audience 路径（wif_oidc 模式必填）")
	impersonateSA := fs.String("impersonate-sa", "", "控制面模拟服务账号邮箱（wif_oidc 模式必填，严禁与 VM SA 混用）")
	wifSubject := fs.String("wif-subject", "", "OIDC JWT subject（wif_oidc 模式可选，默认 kiln:cloud:gcp:<name>）")
	validate := fs.Bool("validate", false, "写入前先在内存中执行连通性探测，失败拒绝写库")
	maxInst := int32Flag(fs, "max-instances", 5, "云账号最大并发实例数")
	maxIdleDisks := fs.String("max-idle-cache-disks", "", "账号空闲缓存盘预算（default/auto 跟随 max-instances，0 不保留空闲盘，N>0 显式上限）")
	enabled := fs.Bool("enabled", true, "是否启用")
	credsFile := fs.String("credentials-file", "-", "凭据 JSON 文件路径（service_account_key 模式生效，- 或省略表示从标准输入读取）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("多余的位置参数：凭据必须通过标准输入或 --credentials-file 传入，不要写在命令行参数中")
	}
	if strings.TrimSpace(*name) == "" {
		return usageErrorf("缺少必填参数 --name")
	}
	set := visitedFlags(fs)
	mode := strings.TrimSpace(*authMode)
	if err := validateCLIAuthMode(mode); err != nil {
		return err
	}
	var creds []byte
	if mode == "wif_oidc" {
		if set["credentials-file"] {
			return usageErrorf("wif_oidc 无密钥模式不能同时传 --credentials-file")
		}
	} else {
		creds, err = a.readCredentialsInput(*credsFile)
		if err != nil {
			return err
		}
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	msg := &apiv1.CreateCloudProviderRequest{
		Name:                      *name,
		Kind:                      *kind,
		ProjectId:                 *projectID,
		Network:                   *network,
		Subnetwork:                *subnetwork,
		ClusterTag:                *clusterTag,
		VmServiceAccountEmail:     *vmSA,
		CredentialsJson:           creds,
		AuthMode:                  mode,
		WifAudience:               *wifAudience,
		ImpersonateServiceAccount: *impersonateSA,
		WifSubject:                *wifSubject,
		ValidateConnection:        *validate,
	}
	if set["enabled"] {
		msg.Enabled = new(*enabled)
	}
	if set["max-instances"] {
		msg.MaxInstances = new(*maxInst)
	}
	if set["max-idle-cache-disks"] {
		val, clearBudget, perr := parseMaxIdleCacheDisksFlag(*maxIdleDisks)
		if perr != nil {
			return perr
		}
		if !clearBudget {
			msg.MaxIdleCacheDisks = val
		}
	}
	resp, err := cl.CreateCloudProvider(ctx, req(msg))
	if err != nil {
		return a.handleProviderWriteError(err)
	}
	p := resp.Msg.Provider
	if a.jsonOutput {
		payload := map[string]any{"ok": true, "provider": toProviderJSON(p)}
		if resp.Msg.Report != nil {
			payload["report"] = toReportJSON(resp.Msg.Report)
		}
		return a.writeJSON(payload)
	}
	if resp.Msg.Report != nil {
		a.printConnectionReport(resp.Msg.Report)
	}
	fmt.Fprintf(a.stdout, "已创建云账号 %s（#%d，%s）\n", p.Name, p.Id, p.CredentialsHint)
	return nil
}

func setOptionalStrFlag(set map[string]bool, name string, val *string, dst **string) {
	if set[name] {
		*dst = new(*val)
	}
}

func (a *app) cloudProviderUpdate(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider update")
	newName := fs.String("name", "", "新的云账号名称")
	kind := fs.String("kind", "", "云厂商类型")
	projectID := fs.String("project-id", "", "GCP 项目 ID")
	network := fs.String("network", "", "VPC 网络")
	subnetwork := fs.String("subnetwork", "", "子网")
	clusterTag := fs.String("cluster-tag", "", "集群隔离标签")
	vmSA := fs.String("vm-service-account", "", "临时 VM 运行服务账号")
	authMode := fs.String("auth-mode", "", "认证模式：service_account_key 或 wif_oidc")
	wifAudience := fs.String("wif-audience", "", "GCP WIF Provider audience 路径")
	impersonateSA := fs.String("impersonate-sa", "", "控制面模拟服务账号邮箱")
	wifSubject := fs.String("wif-subject", "", "OIDC JWT subject")
	validate := fs.Bool("validate", false, "写入前先探测候选配置连通性，失败保旧")
	maxInst := int32Flag(fs, "max-instances", 0, "云账号最大并发实例数")
	maxIdleDisks := fs.String("max-idle-cache-disks", "", "账号空闲缓存盘预算（default/auto 清除并跟随 max-instances，0 不保留空闲盘，N>0 显式上限）")
	enabled := fs.Bool("enabled", true, "是否启用")
	credsFile := fs.String("credentials-file", "", "新凭据 JSON 文件路径（传 - 从 stdin 轮换，不传则保留原凭据）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "cloud provider update ID|NAME [--max-instances N] [...]"); err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErrorf("多余的位置参数：凭据请通过 --credentials-file 传入，不要写在命令行参数中")
	}
	id, targetName, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	set := visitedFlags(fs)
	if len(set) == 0 {
		return usageErrorf("请至少指定一个要更新的参数")
	}
	if set["auth-mode"] {
		mode := strings.TrimSpace(*authMode)
		if err := validateCLIAuthMode(mode); err != nil {
			return err
		}
		if mode == "wif_oidc" && set["credentials-file"] {
			return usageErrorf("wif_oidc 无密钥模式不能同时传 --credentials-file")
		}
	}
	msg := &apiv1.UpdateCloudProviderRequest{
		Id:                 id,
		TargetName:         targetName,
		ValidateConnection: *validate,
	}
	setOptionalStrFlag(set, "name", newName, &msg.Name)
	setOptionalStrFlag(set, "kind", kind, &msg.Kind)
	setOptionalStrFlag(set, "project-id", projectID, &msg.ProjectId)
	setOptionalStrFlag(set, "network", network, &msg.Network)
	setOptionalStrFlag(set, "subnetwork", subnetwork, &msg.Subnetwork)
	setOptionalStrFlag(set, "cluster-tag", clusterTag, &msg.ClusterTag)
	setOptionalStrFlag(set, "vm-service-account", vmSA, &msg.VmServiceAccountEmail)
	setOptionalStrFlag(set, "wif-audience", wifAudience, &msg.WifAudience)
	setOptionalStrFlag(set, "impersonate-sa", impersonateSA, &msg.ImpersonateServiceAccount)
	setOptionalStrFlag(set, "wif-subject", wifSubject, &msg.WifSubject)
	if set["auth-mode"] {
		msg.AuthMode = new(strings.TrimSpace(*authMode))
	}
	if set["max-instances"] {
		msg.MaxInstances = new(*maxInst)
	}
	if set["max-idle-cache-disks"] {
		val, clearBudget, perr := parseMaxIdleCacheDisksFlag(*maxIdleDisks)
		if perr != nil {
			return perr
		}
		if clearBudget {
			msg.ClearMaxIdleCacheDisks = true
		} else {
			msg.MaxIdleCacheDisks = val
		}
	}
	if set["enabled"] {
		msg.Enabled = new(*enabled)
	}
	if set["credentials-file"] {
		creds, rerr := a.readCredentialsInput(*credsFile)
		if rerr != nil {
			return rerr
		}
		msg.CredentialsJson = creds
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.UpdateCloudProvider(ctx, req(msg))
	if err != nil {
		return a.handleProviderWriteError(err)
	}
	p := resp.Msg.Provider
	if a.jsonOutput {
		payload := map[string]any{"ok": true, "provider": toProviderJSON(p)}
		if resp.Msg.Report != nil {
			payload["report"] = toReportJSON(resp.Msg.Report)
		}
		return a.writeJSON(payload)
	}
	if resp.Msg.Report != nil {
		a.printConnectionReport(resp.Msg.Report)
	}
	fmt.Fprintf(a.stdout, "已更新云账号 %s（#%d）\n", p.Name, p.Id)
	return nil
}

func (a *app) cloudProviderRotateCredentials(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider rotate-credentials")
	credsFile := fs.String("credentials-file", "-", "新凭据 JSON 文件路径（- 或省略表示从标准输入读取）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "cloud provider rotate-credentials ID|NAME [--credentials-file PATH|-]"); err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErrorf("多余的位置参数：凭据必须通过标准输入或 --credentials-file 传入，不要写在命令行参数中")
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	creds, err := a.readCredentialsInput(*credsFile)
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.RotateCloudProviderCredentials(ctx, req(&apiv1.RotateCloudProviderCredentialsRequest{
		Id: id, Name: name, CredentialsJson: creds,
	}))
	if err != nil {
		return err
	}
	p := resp.Msg.Provider
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "provider": toProviderJSON(p)})
	}
	fmt.Fprintf(a.stdout, "已轮换云账号 %s 的凭据（%s）\n", p.Name, p.CredentialsHint)
	return nil
}

func (a *app) cloudProviderSetEnabled(ctx context.Context, args []string, enabled bool) error {
	cmdName := "cloud provider disable"
	if enabled {
		cmdName = "cloud provider enable"
	}
	fs := newFlags(cmdName)
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, cmdName+" ID|NAME"); err != nil {
		return err
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SetCloudProviderEnabled(ctx, req(&apiv1.SetCloudProviderEnabledRequest{
		Id: id, Name: name, Enabled: enabled,
	}))
	if err != nil {
		return err
	}
	p := resp.Msg.Provider
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "provider": toProviderJSON(p)})
	}
	if enabled {
		fmt.Fprintf(a.stdout, "已启用云账号 %s\n", p.Name)
	} else {
		fmt.Fprintf(a.stdout, "已停用云账号 %s\n", p.Name)
	}
	return nil
}

func (a *app) cloudProviderTest(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider test")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud provider test ID|NAME"); err != nil {
		return err
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: id, Name: name}))
	if err != nil {
		return err
	}
	prov := resp.Msg.Provider
	rep := resp.Msg.Report
	if a.jsonOutput {
		payload := map[string]any{
			"provider": toProviderJSON(prov),
			"report":   toReportJSON(rep),
		}
		if rep != nil && rep.Ok {
			payload["ok"] = true
			return a.writeJSON(payload)
		}
		msg := "云账号连通性检查失败"
		if rep != nil && rep.ErrorMessage != "" {
			msg = rep.ErrorMessage
		}
		nextSteps := []string{
			"排查配置与权限后重新测试：kiln cloud provider test " + prov.GetName(),
			"如需轮换凭据：kiln cloud provider rotate-credentials " + prov.GetName() + " < key.json",
		}
		if prov.GetAuthMode() == "wif_oidc" {
			nextSteps = []string{
				"检查 Server OIDC 信息与公钥：kiln cloud oidc info --json",
				"排查 WIF 信任或 IAM 权限后重新测试：kiln cloud provider test " + prov.GetName(),
				"如需调整 WIF 配置并先探后写：kiln cloud provider update " + prov.GetName() + " --validate",
			}
		}
		return &cliError{
			Code:      "connection_test_failed",
			Message:   msg,
			NextSteps: nextSteps,
			Details:   payload,
			ExitCode:  exitError,
		}
	}

	a.printConnectionReport(rep)
	if rep == nil || !rep.Ok {
		msg := "云账号连通性检查失败"
		if rep != nil && rep.ErrorMessage != "" {
			msg = rep.ErrorMessage
		}
		return &cliError{Code: "connection_test_failed", Message: msg, ExitCode: exitError}
	}
	fmt.Fprintf(a.stdout, "云账号 %s 连通性检查通过\n", prov.GetName())
	return nil
}

func (a *app) cloudProviderDelete(ctx context.Context, args []string) error {
	fs := newFlags("cloud provider delete")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud provider delete ID|NAME"); err != nil {
		return err
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: id, Name: name}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok": true,
			"deleted": map[string]any{
				"id":   resp.Msg.Id,
				"name": resp.Msg.Name,
			},
		})
	}
	fmt.Fprintf(a.stdout, "已删除云账号 %s（#%d）\n", resp.Msg.Name, resp.Msg.Id)
	return nil
}
