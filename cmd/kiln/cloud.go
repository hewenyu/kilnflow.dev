package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const cloudUsage = `用法：kiln cloud <子命令> [参数] [--json]

全局控制
  cloud status                              查看弹性扩容配置就绪状态、全局开关与当月汇总
  cloud enable                              开启全局弹性扩容开关
  cloud disable                             关闭全局弹性扩容开关

云账号管理
  cloud provider list                       列出全部云账号（脱敏）
  cloud provider get ID|NAME                查看单个云账号详情
  cloud provider create --name NAME --project-id PROJECT [--kind gcp] [--max-instances N]
                        [--max-idle-cache-disks N|default]
                        [--network NET] [--subnetwork SUBNET] [--cluster-tag TAG]
                        [--vm-service-account EMAIL] [--enabled=true|false]
                        [--auth-mode service_account_key|wif_oidc]
                        [--wif-audience AUD --impersonate-sa SA [--wif-subject SUB]]
                        [--credentials-file PATH|-] [--validate]
                                            创建云账号（SA 凭据从 stdin 或文件读取；wif_oidc 为无密钥模式）
  cloud provider update ID|NAME [--name NEW] [--project-id P] [--network NET] [--subnetwork SUB]
                        [--cluster-tag TAG] [--vm-service-account EMAIL] [--max-instances N]
                        [--max-idle-cache-disks N|default]
                        [--enabled=true|false] [--auth-mode service_account_key|wif_oidc]
                        [--wif-audience AUD] [--impersonate-sa SA] [--wif-subject SUB]
                        [--credentials-file PATH|-] [--validate]
                                            更新云账号（未传 --credentials-file 保留原凭据；--validate 先探后写失败保旧）
  cloud provider rotate-credentials ID|NAME [--credentials-file PATH|-]
                                            单独轮换云账号凭据（默认从标准输入读取）
  cloud provider enable ID|NAME             启用云账号
  cloud provider disable ID|NAME            停用云账号
  cloud provider test ID|NAME               执行只读分项连通性诊断并记录健康状态
  cloud provider delete ID|NAME             删除无活跃实例的云账号

自托管 OIDC（GCP WIF 无密钥认证）
  cloud oidc info [--init]                  查看 Server OIDC Issuer 元信息与签名密钥状态
  cloud oidc jwks                           导出标准 JWKS JSON（按需初始化，供 GCP --jwk-json-path 离线验签）
  cloud oidc rotate                         轮换 OIDC 签名密钥（旧公钥保留在 retiring 重叠窗口）

弹性模板管理
  cloud template list [--provider ID|NAME]  列出全部或指定云账号下的弹性模板
  cloud template get ID|NAME                查看单个弹性模板详情
  cloud template create --provider ID|NAME --name NAME --platforms P --executors E
                        --cpu N --memory-gib N --machine-type T --image IMG --zones Z
                        [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
                        [--os-license-cost N] [--disk-monthly-cost N] [--ephemeral-ip-cost N]
                        [--min-billing-seconds N]
                        [--cache-disk] [--cache-disk-size-gb N] [--cache-disk-type TYPE] [...]
                                            创建弹性规格模板
  cloud template update ID|NAME [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
                        [--os-license-cost N] [--disk-monthly-cost N] [--ephemeral-ip-cost N]
                        [--min-billing-seconds N]
                        [--cache-disk | --no-cache-disk] [--cache-disk-size-gb N]
                        [--cache-disk-type TYPE] [...]
                                            更新弹性规格模板（仅修改传入的字段）
  cloud template set-mode ID|NAME off|missing_only|auto
                                            切换模板扩容策略
  cloud template delete ID|NAME             删除无活跃实例与未释放缓存盘的弹性模板

弹性实例、缓存盘与用量
  cloud instance list [--all] [-n 100]      列出活跃弹性实例（--all 查看近期含终态实例）
  cloud instance terminate ID|NAME          手动排空并终止弹性实例
  cloud disk list [--all] [--provider NAME] [--template NAME] [-n 100]
                                            列出活跃缓存数据盘（--all 查看含终态记录）
  cloud disk budget [--max-idle N | --clear]
                                            设置或清除跨账号全局空闲缓存盘总量上限
  cloud disk delete NAME                    请求删除闲置缓存数据盘
  cloud usage [--month YYYY-MM]             查看月度用量明细与当月汇总
`

const bytesPerGiB = 1 << 30

func exactArgs(pos []string, n int, what string) error {
	if len(pos) != n {
		return usageErrorf("用法：kiln %s", what)
	}
	return nil
}

func noExtraArgs(pos []string, what string) error {
	if len(pos) > 0 {
		return usageErrorf("多余的参数 %q；用法：kiln %s", strings.Join(pos, " "), what)
	}
	return nil
}

func isHelpArg(s string) bool {
	return s == "-h" || s == "--help" || s == "help"
}

func parseTargetIDOrName(raw string) (id int64, name string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, "", usageErrorf("缺少目标 ID 或名称")
	}
	if num, ok := strings.CutPrefix(raw, "#"); ok {
		v, perr := strconv.ParseInt(num, 10, 64)
		if perr != nil || v <= 0 {
			return 0, "", usageErrorf("需要正整数 ID：%s", raw)
		}
		return v, "", nil
	}
	if v, perr := strconv.ParseInt(raw, 10, 64); perr == nil && v > 0 && strconv.FormatInt(v, 10) == raw {
		return v, "", nil
	}
	return 0, raw, nil
}

func splitCommaMulti(items []string) []string {
	var out []string
	for _, raw := range items {
		for part := range strings.SplitSeq(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func (a *app) readCredentialsInput(path string) ([]byte, error) {
	path = strings.TrimSpace(path)
	var (
		b   []byte
		err error
	)
	if path == "" || path == "-" {
		if !a.jsonOutput {
			if _, ok := terminalFd(a.stdin); ok {
				fmt.Fprintln(a.stderr, "输入云账号凭据 JSON，以 Ctrl-D 结束：")
			}
		}
		b, err = io.ReadAll(io.LimitReader(a.stdin, maxSecretSize+1))
		if err != nil {
			return nil, fmt.Errorf("读取凭据失败：%w", err)
		}
	} else {
		f, oerr := os.Open(path)
		if oerr != nil {
			return nil, fmt.Errorf("打开凭据文件失败：%w", oerr)
		}
		defer func() { _ = f.Close() }()
		b, err = io.ReadAll(io.LimitReader(f, maxSecretSize+1))
		if err != nil {
			return nil, fmt.Errorf("读取凭据文件失败：%w", err)
		}
	}
	if len(b) > maxSecretSize {
		return nil, usageErrorf("凭据内容超过 %d 字节上限", maxSecretSize)
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return nil, &cliError{
			Code:      "usage_error",
			Message:   "凭据内容为空，请通过标准输入或 --credentials-file 提供凭据 JSON",
			NextSteps: []string{"通过 stdin 传入：kiln cloud provider create ... < key.json"},
			ExitCode:  exitUsage,
		}
	}
	return []byte(trimmed), nil
}

func visitedFlags(fs *flag.FlagSet) map[string]bool {
	m := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { m[f.Name] = true })
	return m
}

func (a *app) cloudCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud 子命令",
				Candidates: []string{"status", "enable", "disable", "provider", "oidc", "template", "instance", "disk", "usage"},
				NextSteps:  []string{"运行 kiln cloud --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudUsage)
		return nil
	}
	switch sub {
	case "status":
		return a.cloudStatus(ctx, rest)
	case "enable":
		return a.cloudSetGlobal(ctx, rest, true)
	case "disable":
		return a.cloudSetGlobal(ctx, rest, false)
	case "provider":
		return a.cloudProviderCmd(ctx, rest)
	case "oidc":
		return a.cloudOIDCCmd(ctx, rest)
	case "template":
		return a.cloudTemplateCmd(ctx, rest)
	case "instance":
		return a.cloudInstanceCmd(ctx, rest)
	case "disk":
		return a.cloudDiskCmd(ctx, rest)
	case "usage":
		return a.cloudUsageCmd(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud 子命令 %q", sub),
			Candidates: []string{"status", "enable", "disable", "provider", "oidc", "template", "instance", "disk", "usage"},
			NextSteps:  []string{"运行 kiln cloud --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) cloudStatus(ctx context.Context, args []string) error {
	fs := newFlags("cloud status")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud status"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":                          true,
			"configured":                  m.Configured,
			"global_enabled":              m.GlobalEnabled,
			"global_max_idle_cache_disks": m.GlobalMaxIdleCacheDisks,
			"idle_cache_disks":            m.IdleCacheDisks,
			"supported_kinds":             nonNilSlice(m.SupportedKinds),
			"current_month":               toMonthSummaryJSON(m.CurrentMonth),
		})
	}
	fmt.Fprintf(a.stdout, "配置就绪：%s\n", boolText(m.Configured, "是", "否（需配置 KILN_MASTER_KEY）"))
	fmt.Fprintf(a.stdout, "全局开关：%s\n", boolText(m.GlobalEnabled, "开启", "关闭"))
	fmt.Fprintf(a.stdout, "空闲缓存盘：%d（全局上限：%s）\n", m.IdleCacheDisks, formatGlobalDiskBudget(m.GlobalMaxIdleCacheDisks))
	fmt.Fprintf(a.stdout, "支持厂商：%s\n", strings.Join(m.SupportedKinds, ", "))
	if cm := m.CurrentMonth; cm != nil {
		fmt.Fprintf(a.stdout, "当月汇总（%s）：活跃实例 %d（启动中 %d），启动 %d，抢占 %d，累计时长 %ds（有效执行 %ds，有效率 %s），估算费用 $%.4f（算力 $%.4f / 授权 $%.4f / 磁盘 $%.4f / IP $%.4f）\n",
			cm.Month, cm.ActiveInstances, cm.BootingInstances, cm.Launches, cm.Preemptions,
			cm.RuntimeSeconds, cm.ExecSeconds, formatExecEfficiency(cm.ExecSeconds, cm.RuntimeSeconds),
			cm.EstimatedCostUsd, cm.ComputeCostUsd, cm.LicenseCostUsd, cm.DiskCostUsd, cm.IpCostUsd)
	}
	return nil
}

func (a *app) cloudSetGlobal(ctx context.Context, args []string, enabled bool) error {
	name := "cloud disable"
	if enabled {
		name = "cloud enable"
	}
	fs := newFlags(name)
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, name); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SetAutoscaleGlobal(ctx, req(&apiv1.SetAutoscaleGlobalRequest{Enabled: enabled}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":             true,
			"global_enabled": resp.Msg.GlobalEnabled,
		})
	}
	if resp.Msg.GlobalEnabled {
		fmt.Fprintln(a.stdout, "已开启全局弹性扩容")
	} else {
		fmt.Fprintln(a.stdout, "已关闭全局弹性扩容")
	}
	return nil
}
