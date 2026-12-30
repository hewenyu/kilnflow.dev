package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const cloudInstanceUsage = `用法：kiln cloud instance <子命令> [参数] [--json]

  list [--all] [-n 100]                     列出活跃或近期弹性实例
  terminate ID|NAME                         手动排空并终止弹性实例
`

const cloudDiskUsage = `用法：kiln cloud disk <子命令> [参数] [--json]

  list [--all] [--template NAME] [-n 100]   列出活跃缓存数据盘（--all 包含终态记录）
  delete NAME                               请求删除闲置缓存数据盘（挂载中的盘需先终止实例）
`

const cloudOIDCUsage = `用法：kiln cloud oidc <子命令> [参数] [--json]

  info [--init]                             查看 Server 自托管 OIDC Issuer 信息与密钥状态
  jwks                                      按需初始化并导出标准 JWKS JSON（用于 --jwk-json-path 离线验签）
  rotate                                    轮换 OIDC 签名密钥并保留双公钥重叠窗口
`

func (a *app) cloudInstanceCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud instance 子命令",
				Candidates: []string{"list", "terminate"},
				NextSteps:  []string{"运行 kiln cloud instance --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudInstanceUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudInstanceUsage)
		return nil
	}
	switch sub {
	case "list":
		return a.cloudInstanceList(ctx, rest)
	case "terminate":
		return a.cloudInstanceTerminate(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud instance 子命令 %q", sub),
			Candidates: []string{"list", "terminate"},
			NextSteps:  []string{"运行 kiln cloud instance --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) cloudInstanceList(ctx context.Context, args []string) error {
	fs := newFlags("cloud instance list")
	all := fs.Bool("all", false, "包含近期已结束的实例")
	limit := int32Flag(fs, "n", 100, "最多返回的记录数（与 --all 配合使用）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud instance list [--all] [-n 100]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListCloudInstances(ctx, req(&apiv1.ListCloudInstancesRequest{
		ActiveOnly: !*all,
		Limit:      *limit,
	}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		list := make([]cloudInstanceJSON, 0, len(resp.Msg.Instances))
		for _, inst := range resp.Msg.Instances {
			list = append(list, toInstanceJSON(inst))
		}
		return a.writeJSON(map[string]any{"ok": true, "instances": list})
	}
	rows := make([][]string, 0, len(resp.Msg.Instances))
	for _, i := range resp.Msg.Instances {
		reason := i.TriggerReason
		if i.TerminationReason != "" {
			reason = reason + "/" + i.TerminationReason
		}
		rows = append(rows, []string{
			strconv.FormatInt(i.Id, 10),
			i.Name,
			i.State,
			i.ProviderName,
			i.TemplateName,
			i.Zone,
			cmp.Or(i.CacheDiskName, "-"),
			boolText(i.Spot, "spot", "on-demand"),
			strconv.FormatInt(int64(i.JobsExecuted), 10),
			reason,
			time.Unix(i.CreatedAt, 0).Format("2006-01-02 15:04"),
		})
	}
	a.table("ID\t名称\t状态\t云账号\t模板\t可用区\t缓存盘\t计费\t任务数\t原因\t创建时间", rows)
	return nil
}

func (a *app) cloudInstanceTerminate(ctx context.Context, args []string) error {
	fs := newFlags("cloud instance terminate")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud instance terminate ID|NAME"); err != nil {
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
	resp, err := cl.TerminateCloudInstance(ctx, req(&apiv1.TerminateCloudInstanceRequest{Id: id, Name: name}))
	if err != nil {
		return err
	}
	inst := resp.Msg.Instance
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "instance": toInstanceJSON(inst)})
	}
	fmt.Fprintf(a.stdout, "已请求排空并终止实例 %s（状态：%s）\n", inst.Name, inst.State)
	return nil
}

func (a *app) cloudDiskCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud disk 子命令",
				Candidates: []string{"list", "delete"},
				NextSteps:  []string{"运行 kiln cloud disk --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudDiskUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudDiskUsage)
		return nil
	}
	switch sub {
	case "list":
		return a.cloudDiskList(ctx, rest)
	case "delete":
		return a.cloudDiskDelete(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud disk 子命令 %q", sub),
			Candidates: []string{"list", "delete"},
			NextSteps:  []string{"运行 kiln cloud disk --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) cloudDiskList(ctx context.Context, args []string) error {
	fs := newFlags("cloud disk list")
	all := fs.Bool("all", false, "包含已删除或失败的终态缓存数据盘")
	template := fs.String("template", "", "按弹性模板名称筛选")
	limit := int32Flag(fs, "n", 100, "最多返回的记录数")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud disk list [--all] [--template NAME] [-n 100]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{
		IncludeTerminal: *all,
		Template:        *template,
		Limit:           *limit,
	}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		list := make([]cloudCacheDiskJSON, 0, len(resp.Msg.Disks))
		for _, d := range resp.Msg.Disks {
			list = append(list, toCacheDiskJSON(d))
		}
		return a.writeJSON(map[string]any{"ok": true, "disks": list})
	}
	rows := make([][]string, 0, len(resp.Msg.Disks))
	for _, d := range resp.Msg.Disks {
		rows = append(rows, []string{
			d.Name,
			d.State,
			d.TemplateName,
			cmp.Or(d.Zone, "-"),
			fmt.Sprintf("%dGB/%s", d.SizeGb, cmp.Or(d.DiskType, "-")),
			cmp.Or(d.AttachedInstanceName, "-"),
			strconv.FormatInt(int64(d.BootFailures), 10),
			ago(d.LastUsedAt),
			truncate(d.LastError, 48),
		})
	}
	a.table("名称\t状态\t模板\t可用区\t规格\t绑定实例\t失败\t最近使用\t最近错误", rows)
	return nil
}

func (a *app) cloudDiskDelete(ctx context.Context, args []string) error {
	fs := newFlags("cloud disk delete")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud disk delete NAME"); err != nil {
		return err
	}
	name := strings.TrimSpace(pos[0])
	if name == "" {
		return usageErrorf("缓存数据盘名称不能为空")
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: name}))
	if err != nil {
		return err
	}
	d := resp.Msg.Disk
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "disk": toCacheDiskJSON(d)})
	}
	fmt.Fprintf(a.stdout, "已标记缓存数据盘 %s 待销毁（状态：%s）\n", d.Name, d.State)
	return nil
}

func (a *app) cloudUsageCmd(ctx context.Context, args []string) error {
	fs := newFlags("cloud usage")
	month := fs.String("month", "", "按月份筛选（YYYY-MM，空表示全部月份）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud usage [--month YYYY-MM]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetCloudUsage(ctx, req(&apiv1.GetCloudUsageRequest{Month: *month}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		rows := make([]cloudUsageRowJSON, 0, len(resp.Msg.MonthlyUsage))
		for _, u := range resp.Msg.MonthlyUsage {
			rows = append(rows, cloudUsageRowJSON{
				Month:             u.Month,
				ProviderKind:      u.ProviderKind,
				ProviderName:      u.ProviderName,
				TemplateName:      u.TemplateName,
				Spot:              u.Spot,
				Launches:          u.Launches,
				Failures:          u.Failures,
				Preemptions:       u.Preemptions,
				JobsExecuted:      u.JobsExecuted,
				RuntimeSeconds:    u.RuntimeSeconds,
				ExecSeconds:       u.ExecSeconds,
				ExecEfficiencyPct: execEfficiencyPct(u.ExecSeconds, u.RuntimeSeconds),
				ComputeCostUSD:    u.ComputeCostUsd,
				LicenseCostUSD:    u.LicenseCostUsd,
				DiskCostUSD:       u.DiskCostUsd,
				IPCostUSD:         u.IpCostUsd,
				EstimatedCostUSD:  u.EstimatedCostUsd,
				UpdatedAt:         u.UpdatedAt,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":            true,
			"current_month": toMonthSummaryJSON(resp.Msg.CurrentMonth),
			"monthly_usage": rows,
		})
	}
	if cm := resp.Msg.CurrentMonth; cm != nil {
		fmt.Fprintf(a.stdout, "当月汇总（%s）：活跃实例 %d（启动中 %d），启动 %d，抢占 %d，累计时长 %ds（有效执行 %ds，有效率 %s），估算费用 $%.4f（算力 $%.4f / 授权 $%.4f / 磁盘 $%.4f / IP $%.4f）\n",
			cm.Month, cm.ActiveInstances, cm.BootingInstances, cm.Launches, cm.Preemptions,
			cm.RuntimeSeconds, cm.ExecSeconds, formatExecEfficiency(cm.ExecSeconds, cm.RuntimeSeconds),
			cm.EstimatedCostUsd, cm.ComputeCostUsd, cm.LicenseCostUsd, cm.DiskCostUsd, cm.IpCostUsd)
	}
	rows := make([][]string, 0, len(resp.Msg.MonthlyUsage))
	for _, u := range resp.Msg.MonthlyUsage {
		rows = append(rows, []string{
			u.Month,
			u.ProviderName,
			u.TemplateName,
			boolText(u.Spot, "spot", "on-demand"),
			strconv.FormatInt(int64(u.Launches), 10),
			strconv.FormatInt(int64(u.Failures), 10),
			strconv.FormatInt(int64(u.Preemptions), 10),
			strconv.FormatInt(int64(u.JobsExecuted), 10),
			strconv.FormatInt(u.RuntimeSeconds, 10),
			formatExecEfficiency(u.ExecSeconds, u.RuntimeSeconds),
			fmt.Sprintf("$%.4f", u.ComputeCostUsd),
			fmt.Sprintf("$%.4f", u.LicenseCostUsd),
			fmt.Sprintf("$%.4f", u.DiskCostUsd),
			fmt.Sprintf("$%.4f", u.IpCostUsd),
			fmt.Sprintf("$%.4f", u.EstimatedCostUsd),
		})
	}
	a.table("月份\t云账号\t模板\t计费\t启动\t失败\t抢占\t任务\t时长(s)\t有效率\t算力\t授权\t磁盘\tIP\t总费用", rows)
	return nil
}

func (a *app) cloudOIDCCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud oidc 子命令",
				Candidates: []string{"info", "jwks", "rotate"},
				NextSteps:  []string{"运行 kiln cloud oidc --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudOIDCUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudOIDCUsage)
		return nil
	}
	switch sub {
	case "info":
		return a.cloudOIDCInfo(ctx, rest)
	case "jwks":
		return a.cloudOIDCJWKS(ctx, rest)
	case "rotate":
		return a.cloudOIDCRotate(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud oidc 子命令 %q", sub),
			Candidates: []string{"info", "jwks", "rotate"},
			NextSteps:  []string{"运行 kiln cloud oidc --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) printOIDCInfo(info *apiv1.CloudOIDCInfo) {
	fmt.Fprintf(a.stdout, "Issuer URI：%s\nJWKS URI：%s\nHTTPS 就绪：%s\n已初始化：%s\n当前 Active KID：%s\n默认 Subject 前缀：%s\n",
		info.IssuerUri, info.JwksUri,
		boolText(info.HttpsReady, "是", "否（生产模式要求 KILN_PUBLIC_URL 使用 https://）"),
		boolText(info.Initialized, "是", "否"),
		info.ActiveKid, info.SubjectPrefix)
	if len(info.Keys) == 0 {
		return
	}
	rows := make([][]string, 0, len(info.Keys))
	for _, k := range info.Keys {
		rows = append(rows, []string{
			k.Kid,
			k.Alg,
			k.State,
			ago(k.CreatedAt),
			ago(k.RotatedAt),
			ago(k.ExpiresAt),
		})
	}
	a.table("KID\t算法\t状态\t创建时间\t轮换时间\t过期时间", rows)
}

func (a *app) cloudOIDCInfo(ctx context.Context, args []string) error {
	fs := newFlags("cloud oidc info")
	initKey := fs.Bool("init", false, "若尚未初始化签名密钥则按需生成")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud oidc info [--init]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: *initKey}))
	if err != nil {
		return err
	}
	info := resp.Msg.Info
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "oidc": toOIDCInfoJSON(info)})
	}
	a.printOIDCInfo(info)
	return nil
}

func (a *app) cloudOIDCJWKS(ctx context.Context, args []string) error {
	fs := newFlags("cloud oidc jwks")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud oidc jwks"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetCloudOIDCInfo(ctx, req(&apiv1.GetCloudOIDCInfoRequest{EnsureKey: true}))
	if err != nil {
		return err
	}
	info := resp.Msg.Info
	if a.jsonOutput {
		var parsed any
		if info.JwksJson != "" {
			_ = json.Unmarshal([]byte(info.JwksJson), &parsed)
		}
		return a.writeJSON(map[string]any{
			"ok":         true,
			"issuer_uri": info.IssuerUri,
			"jwks_uri":   info.JwksUri,
			"active_kid": info.ActiveKid,
			"jwks":       parsed,
			"jwks_json":  info.JwksJson,
		})
	}
	fmt.Fprintln(a.stdout, info.JwksJson)
	return nil
}

func (a *app) cloudOIDCRotate(ctx context.Context, args []string) error {
	fs := newFlags("cloud oidc rotate")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud oidc rotate"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.RotateCloudOIDCKey(ctx, req(&apiv1.RotateCloudOIDCKeyRequest{}))
	if err != nil {
		return err
	}
	info := resp.Msg.Info
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "oidc": toOIDCInfoJSON(info)})
	}
	fmt.Fprintf(a.stdout, "已轮换 OIDC 签名密钥，新 Active KID：%s\n", info.ActiveKid)
	a.printOIDCInfo(info)
	return nil
}
