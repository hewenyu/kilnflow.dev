package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const cloudTemplateUsage = `用法：kiln cloud template <子命令> [参数] [--json]

  list [--provider ID|NAME]                 列出弹性模板
  get ID|NAME                               查看模板详情
  create --provider ID|NAME --name NAME --platforms P --executors E --cpu N --memory-gib N --machine-type T --image IMG --zones Z
         [--nominal-capacity]
         [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
         [--os-license-cost N] [--disk-monthly-cost N] [--ephemeral-ip-cost N] [--min-billing-seconds N]
         [--cache-disk] [--cache-disk-size-gb N] [--cache-disk-type TYPE] [...]
                                            创建弹性模板
  update ID|NAME [--nominal-capacity | --no-nominal-capacity]
         [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
         [--os-license-cost N] [--disk-monthly-cost N] [--ephemeral-ip-cost N] [--min-billing-seconds N]
         [--cache-disk | --no-cache-disk] [--cache-disk-size-gb N] [--cache-disk-type TYPE] [...]
                                            更新弹性模板
  set-mode ID|NAME off|missing_only|auto    切换扩容策略
  delete ID|NAME                            删除弹性模板
`

const (
	maxMemoryGiB           = float64(math.MaxInt64 / bytesPerGiB)
	defaultCacheDiskSizeGB = 60
	minCacheDiskSizeGB     = 10
	maxCacheDiskSizeGB     = 65536
)

func parseMemoryGiBBytes(gib float64) (int64, error) {
	if math.IsNaN(gib) || math.IsInf(gib, 0) || gib <= 0 || gib > maxMemoryGiB {
		return 0, usageErrorf("无效的内存规格 --memory-gib=%v：必须是大于 0 的有限数值", gib)
	}
	bytes := math.Round(gib * float64(bytesPerGiB))
	if math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes <= 0 || bytes >= float64(math.MaxInt64) {
		return 0, usageErrorf("无效的内存规格 --memory-gib=%v：超出有效范围", gib)
	}
	return int64(bytes), nil
}

func (a *app) cloudTemplateCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if sub == "" {
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 cloud template 子命令",
				Candidates: []string{"list", "get", "create", "update", "set-mode", "delete"},
				NextSteps:  []string{"运行 kiln cloud template --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, cloudTemplateUsage)
		return &usageError{}
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudTemplateUsage)
		return nil
	}
	switch sub {
	case "list":
		return a.cloudTemplateList(ctx, rest)
	case "get":
		return a.cloudTemplateGet(ctx, rest)
	case "create":
		return a.cloudTemplateCreate(ctx, rest)
	case "update":
		return a.cloudTemplateUpdate(ctx, rest)
	case "set-mode":
		return a.cloudTemplateSetMode(ctx, rest)
	case "delete":
		return a.cloudTemplateDelete(ctx, rest)
	default:
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud template 子命令 %q", sub),
			Candidates: []string{"list", "get", "create", "update", "set-mode", "delete"},
			NextSteps:  []string{"运行 kiln cloud template --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func (a *app) cloudTemplateList(ctx context.Context, args []string) error {
	fs := newFlags("cloud template list")
	provider := fs.String("provider", "", "按云账号 ID 或名称筛选")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud template list [--provider ID|NAME]"); err != nil {
		return err
	}
	var provID int64
	var provName string
	if strings.TrimSpace(*provider) != "" {
		var err error
		provID, provName, err = parseTargetIDOrName(*provider)
		if err != nil {
			return err
		}
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListCloudTemplates(ctx, req(&apiv1.ListCloudTemplatesRequest{
		ProviderId: provID, ProviderName: provName,
	}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		list := make([]cloudTemplateJSON, 0, len(resp.Msg.Templates))
		for _, t := range resp.Msg.Templates {
			list = append(list, toTemplateJSON(t))
		}
		return a.writeJSON(map[string]any{"ok": true, "templates": list})
	}
	rows := make([][]string, 0, len(resp.Msg.Templates))
	for _, t := range resp.Msg.Templates {
		memGiB := float64(t.MemoryBytes) / float64(bytesPerGiB)
		schedGiB := float64(templateSchedulableMemoryBytes(t.MemoryBytes, t.MaxJobs, t.NominalCapacity)) / float64(bytesPerGiB)
		spec := fmt.Sprintf("%.1fc/%.1fGiB", t.Cpu, memGiB)
		if t.NominalCapacity {
			spec = fmt.Sprintf("%sC%sG(套餐，规划%sGiB)", formatCompactNumber(t.Cpu), formatCompactNumber(memGiB), formatCompactNumber(schedGiB))
		}
		cacheDisk := "-"
		if t.CacheDiskEnabled {
			cacheDisk = fmt.Sprintf("%dGB", t.CacheDiskSizeGb)
			if t.CacheDiskType != "" {
				cacheDisk += "/" + t.CacheDiskType
			}
		}
		fastIdle := "关闭"
		if t.FastIdleTimeoutSeconds > 0 {
			fastIdle = fmt.Sprintf("%ds", t.FastIdleTimeoutSeconds)
		}
		rows = append(rows, []string{
			strconv.FormatInt(t.Id, 10),
			t.Name,
			t.ProviderName,
			t.Pool,
			t.ScaleMode,
			strings.Join(t.Platforms, ","),
			spec,
			boolText(t.Spot, "spot", "on-demand"),
			strconv.FormatInt(int64(t.MaxInstances), 10),
			t.MachineType,
			cacheDisk,
			fastIdle,
			cmp.Or(t.NetworkTier, "STANDARD"),
		})
	}
	a.table("ID\t名称\t云账号\tPool\t模式\t平台\t规格\t计费\t上限\t机型\t缓存盘\t快速回收\t网络层级", rows)
	return nil
}

func (a *app) cloudTemplateGet(ctx context.Context, args []string) error {
	fs := newFlags("cloud template get")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud template get ID|NAME"); err != nil {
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
	resp, err := cl.GetCloudTemplate(ctx, req(&apiv1.GetCloudTemplateRequest{Id: id, Name: name}))
	if err != nil {
		return err
	}
	t := resp.Msg.Template
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "template": toTemplateJSON(t)})
	}
	cacheDiskDesc := "关闭"
	if t.CacheDiskEnabled {
		dt := t.CacheDiskType
		if dt == "" {
			dt = fmt.Sprintf("继承系统盘(%s)", t.DiskType)
		}
		cacheDiskDesc = fmt.Sprintf("开启（%d GB，%s）", t.CacheDiskSizeGb, dt)
	}
	fastIdleDesc := "关闭"
	if t.FastIdleTimeoutSeconds > 0 {
		fastIdleDesc = fmt.Sprintf("%ds", t.FastIdleTimeoutSeconds)
	}
	memGiB := float64(t.MemoryBytes) / float64(bytesPerGiB)
	schedGiB := float64(templateSchedulableMemoryBytes(t.MemoryBytes, t.MaxJobs, t.NominalCapacity)) / float64(bytesPerGiB)
	specLine := fmt.Sprintf("规格：%.1f CPU / %.1f GiB / 最多 %d 并发（精确匹配；规划可调度内存 %s GiB）", t.Cpu, memGiB, t.MaxJobs, formatCompactNumber(schedGiB))
	if t.NominalCapacity {
		specLine = fmt.Sprintf("套餐规格：%s CPU / %s GiB（%sC%sG，独占套餐匹配，最多 %d 并发）\n规划可调度内存（严格模式）：%s GiB",
			formatCompactNumber(t.Cpu), formatCompactNumber(memGiB), formatCompactNumber(t.Cpu), formatCompactNumber(memGiB), t.MaxJobs, formatCompactNumber(schedGiB))
	}
	fmt.Fprintf(a.stdout, "ID：%d\n名称：%s\n云账号：%s（#%d，%s）\nPool：%s\n扩容模式：%s\n平台：%s\n执行器：%s\n%s\n计费：%s（算力 $%.4f/h，授权 $%.4f/vCPU·h，磁盘 $%.4f/GB·月，IP $%.4f/h，最低计费 %ds）\n优先级：%d  实例上限：%d\n超时：宽限 %ds / 空闲 %ds / 首空 %ds / 快回 %s / 最长 %ds\n机型：%s  镜像：%s\n磁盘：%d GB（%s）  公网 IP：%s  网络层级：%s\n缓存盘：%s\n可用区：%s\nRunner 下载地址：%s\n",
		t.Id, t.Name, t.ProviderName, t.ProviderId, t.ProviderKind, t.Pool, t.ScaleMode,
		strings.Join(t.Platforms, ", "), strings.Join(t.Executors, ", "),
		specLine,
		boolText(t.Spot, "Spot", "按需"), t.HourlyCostUsd, t.OsLicensePerVcpuHourlyUsd, t.DiskGbMonthlyUsd, t.EphemeralIpHourlyUsd, t.MinBillingSeconds,
		t.Priority, t.MaxInstances,
		t.QueueGraceSeconds, t.IdleTimeoutSeconds, t.FirstIdleTimeoutSeconds, fastIdleDesc, t.MaxLifetimeSeconds,
		t.MachineType, t.Image, t.DiskSizeGb, t.DiskType, boolText(t.ExternalIp, "是", "否"), cmp.Or(t.NetworkTier, "STANDARD"),
		cacheDiskDesc,
		strings.Join(t.Zones, ", "), t.RunnerDownloadUrl)
	return nil
}

type templateFlags struct {
	provider           *string
	name               *string
	pool               *string
	scaleMode          *string
	platforms          multi
	executors          multi
	cpu                *float64
	memoryGiB          *float64
	maxJobs            *int32
	nominalCapacity    *bool
	spot               *bool
	hourlyCostUSD      *float64
	osLicenseCostUSD   *float64
	diskMonthlyCostUSD *float64
	ephemeralIPCostUSD *float64
	minBillingSeconds  *int32
	priority           *int32
	maxInstances       *int32
	queueGraceSec      *int32
	idleTimeoutSec     *int32
	firstIdleSec       *int32
	fastIdleTimeout    *int32
	maxLifetimeSec     *int32
	machineType        *string
	image              *string
	diskSizeGB         *int64
	diskType           *string
	cacheDisk          *bool
	cacheDiskSizeGB    *int32
	cacheDiskType      *string
	zones              multi
	externalIP         *bool
	networkTier        *string
	runnerDownloadURL  *string
	startupExtra       *string
	networkTags        multi
}

func registerTemplateFlags(fs *flag.FlagSet) *templateFlags {
	tf := &templateFlags{
		provider:           fs.String("provider", "", "所属云账号 ID 或名称"),
		name:               fs.String("name", "", "模板名称"),
		pool:               fs.String("pool", "", "Runner pool（默认 default）"),
		scaleMode:          fs.String("scale-mode", "", "扩容模式（off / missing_only / auto）"),
		cpu:                fs.Float64("cpu", 0, "CPU 核数"),
		memoryGiB:          fs.Float64("memory-gib", 0, "内存（GiB）"),
		maxJobs:            int32Flag(fs, "max-jobs", 1, "单机最大并发 job 数"),
		nominalCapacity:    fs.Bool("nominal-capacity", false, "启用独占弹性机标称套餐匹配（仅 max_jobs = 1 允许）"),
		spot:               fs.Bool("spot", true, "是否使用 Spot 抢占式实例"),
		hourlyCostUSD:      fs.Float64("hourly-cost-usd", 0, "估算每小时算力费用（USD）"),
		osLicenseCostUSD:   fs.Float64("os-license-cost", 0, "每 vCPU 每小时 OS 授权费用（USD，如 Windows 授权）"),
		diskMonthlyCostUSD: fs.Float64("disk-monthly-cost", 0, "每 GB 每月磁盘存储费用（USD，用于系统盘与缓存盘）"),
		ephemeralIPCostUSD: fs.Float64("ephemeral-ip-cost", 0, "每小时公网临时 IP 费用（USD）"),
		minBillingSeconds:  int32Flag(fs, "min-billing-seconds", 60, "单实例最低计费时长（秒，默认 60）"),
		priority:           int32Flag(fs, "priority", 100, "模板优先级（数值越小越优先）"),
		maxInstances:       int32Flag(fs, "max-instances", 2, "模板最大并发实例数"),
		queueGraceSec:      int32Flag(fs, "queue-grace-seconds", 60, "溢出扩容排队宽限时间（秒）"),
		idleTimeoutSec:     int32Flag(fs, "idle-timeout-seconds", 600, "完成任务后空闲回收时间（秒）"),
		firstIdleSec:       int32Flag(fs, "first-idle-timeout-seconds", 300, "首次空闲回收时间（秒）"),
		fastIdleTimeout:    int32Flag(fs, "fast-idle-timeout", 60, "空队列快速空闲回收时间（秒，0 表示关闭；默认 60，Windows 默认 30）"),
		maxLifetimeSec:     int32Flag(fs, "max-lifetime-seconds", 21600, "最大存活时间（秒）"),
		machineType:        fs.String("machine-type", "", "云主机机型（如 e2-standard-4）"),
		image:              fs.String("image", "", "系统镜像路径"),
		diskSizeGB:         fs.Int64("disk-size-gb", 50, "系统盘大小（GB）"),
		diskType:           fs.String("disk-type", "", "系统盘类型（默认 pd-balanced）"),
		cacheDisk:          fs.Bool("cache-disk", false, "是否启用持久化缓存数据盘"),
		cacheDiskSizeGB:    int32Flag(fs, "cache-disk-size-gb", defaultCacheDiskSizeGB, "缓存数据盘大小（GB，启用时默认 60，范围 10-65536）"),
		cacheDiskType:      fs.String("cache-disk-type", "", "缓存数据盘类型（留空继承系统盘 disk_type；更新时传空字符串可清空）"),
		externalIP:         fs.Bool("external-ip", true, "是否分配公网临时 IP"),
		networkTier:        fs.String("network-tier", "", "GCP 公网网络层级（STANDARD 或 PREMIUM，默认 STANDARD）"),
		runnerDownloadURL:  fs.String("runner-download-url", "", "Runner 二进制下载地址"),
		startupExtra:       fs.String("startup-extra", "", "额外启动脚本"),
	}
	fs.Var(&tf.platforms, "platforms", "目标平台（逗号分隔或重复传入，如 linux/amd64）")
	fs.Var(&tf.executors, "executors", "执行器（逗号分隔或重复传入，如 host,oci）")
	fs.Var(&tf.zones, "zones", "候选可用区（逗号分隔或重复传入，如 us-central1-a,us-central1-b）")
	fs.Var(&tf.networkTags, "network-tags", "GCP 网络标签（逗号分隔或重复传入）")
	return tf
}

func validateCacheDiskSizeFlag(sizeGB int32, enabled, enabledKnown bool) error {
	if sizeGB < 0 {
		return usageErrorf("--cache-disk-size-gb 不能为负数：%d", sizeGB)
	}
	if enabledKnown && enabled {
		if sizeGB < minCacheDiskSizeGB || sizeGB > maxCacheDiskSizeGB {
			return usageErrorf("启用缓存数据盘时 --cache-disk-size-gb 必须在 %d 到 %d GB 之间：%d", minCacheDiskSizeGB, maxCacheDiskSizeGB, sizeGB)
		}
		return nil
	}
	if sizeGB != 0 && (sizeGB < minCacheDiskSizeGB || sizeGB > maxCacheDiskSizeGB) {
		return usageErrorf("--cache-disk-size-gb 必须为 0 或在 %d 到 %d GB 之间：%d", minCacheDiskSizeGB, maxCacheDiskSizeGB, sizeGB)
	}
	return nil
}

func validateCacheDiskTypeFlag(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if raw != "" && trimmed == "" {
		return usageErrorf("--cache-disk-type 不能仅包含空白字符")
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return usageErrorf("--cache-disk-type 无效：%q", raw)
	}
	return nil
}

func (a *app) cloudTemplateCreate(ctx context.Context, args []string) error {
	fs := newFlags("cloud template create")
	tf := registerTemplateFlags(fs)
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud template create --provider ID|NAME --name NAME [...]"); err != nil {
		return err
	}
	if strings.TrimSpace(*tf.provider) == "" || strings.TrimSpace(*tf.name) == "" {
		return usageErrorf("缺少必填参数 --provider 或 --name")
	}
	memBytes, err := parseMemoryGiBBytes(*tf.memoryGiB)
	if err != nil {
		return err
	}
	provID, provName, err := parseTargetIDOrName(*tf.provider)
	if err != nil {
		return err
	}
	set := visitedFlags(fs)
	if set["cache-disk-size-gb"] {
		if err := validateCacheDiskSizeFlag(*tf.cacheDiskSizeGB, *tf.cacheDisk, true); err != nil {
			return err
		}
	}
	if set["cache-disk-type"] {
		if err := validateCacheDiskTypeFlag(*tf.cacheDiskType); err != nil {
			return err
		}
	}
	if *tf.nominalCapacity && set["max-jobs"] && *tf.maxJobs != 1 {
		return usageErrorf("--nominal-capacity 仅允许在 --max-jobs=1 时启用")
	}
	msg := &apiv1.CreateCloudTemplateRequest{
		ProviderId:                provID,
		ProviderName:              provName,
		Name:                      *tf.name,
		Pool:                      *tf.pool,
		ScaleMode:                 *tf.scaleMode,
		Platforms:                 splitCommaMulti(tf.platforms),
		Executors:                 splitCommaMulti(tf.executors),
		Cpu:                       *tf.cpu,
		MemoryBytes:               memBytes,
		NominalCapacity:           *tf.nominalCapacity,
		HourlyCostUsd:             *tf.hourlyCostUSD,
		OsLicensePerVcpuHourlyUsd: *tf.osLicenseCostUSD,
		DiskGbMonthlyUsd:          *tf.diskMonthlyCostUSD,
		EphemeralIpHourlyUsd:      *tf.ephemeralIPCostUSD,
		MachineType:               *tf.machineType,
		Image:                     *tf.image,
		DiskType:                  *tf.diskType,
		CacheDiskEnabled:          *tf.cacheDisk,
		CacheDiskType:             *tf.cacheDiskType,
		Zones:                     splitCommaMulti(tf.zones),
		NetworkTier:               *tf.networkTier,
		RunnerDownloadUrl:         *tf.runnerDownloadURL,
		StartupExtra:              *tf.startupExtra,
		NetworkTags:               splitCommaMulti(tf.networkTags),
	}
	if set["max-jobs"] {
		msg.MaxJobs = new(*tf.maxJobs)
	}
	if set["spot"] {
		msg.Spot = new(*tf.spot)
	}
	if set["priority"] {
		msg.Priority = new(*tf.priority)
	}
	if set["max-instances"] {
		msg.MaxInstances = new(*tf.maxInstances)
	}
	if set["queue-grace-seconds"] {
		msg.QueueGraceSeconds = new(*tf.queueGraceSec)
	}
	if set["idle-timeout-seconds"] {
		msg.IdleTimeoutSeconds = new(*tf.idleTimeoutSec)
	}
	if set["first-idle-timeout-seconds"] {
		msg.FirstIdleTimeoutSeconds = new(*tf.firstIdleSec)
	}
	if set["fast-idle-timeout"] {
		msg.FastIdleTimeoutSeconds = new(*tf.fastIdleTimeout)
	}
	if set["max-lifetime-seconds"] {
		msg.MaxLifetimeSeconds = new(*tf.maxLifetimeSec)
	}
	if set["disk-size-gb"] {
		msg.DiskSizeGb = new(*tf.diskSizeGB)
	}
	if set["cache-disk-size-gb"] {
		msg.CacheDiskSizeGb = new(*tf.cacheDiskSizeGB)
	}
	if set["external-ip"] {
		msg.ExternalIp = new(*tf.externalIP)
	}
	if set["min-billing-seconds"] {
		msg.MinBillingSeconds = new(*tf.minBillingSeconds)
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.CreateCloudTemplate(ctx, req(msg))
	if err != nil {
		return err
	}
	t := resp.Msg.Template
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "template": toTemplateJSON(t)})
	}
	fmt.Fprintf(a.stdout, "已创建弹性模板 %s（#%d）\n", t.Name, t.Id)
	return nil
}

func (a *app) cloudTemplateUpdate(ctx context.Context, args []string) error {
	fs := newFlags("cloud template update")
	tf := registerTemplateFlags(fs)
	noCacheDisk := fs.Bool("no-cache-disk", false, "关闭持久化缓存数据盘")
	noNominalCapacity := fs.Bool("no-nominal-capacity", false, "关闭独占弹性机标称套餐匹配")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud template update ID|NAME [--max-instances N] [...]"); err != nil {
		return err
	}
	id, targetName, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	set := visitedFlags(fs)
	if len(set) == 0 {
		return usageErrorf("请至少指定一个要更新的参数")
	}
	msg := &apiv1.UpdateCloudTemplateRequest{Id: id, TargetName: targetName}
	if err := applyTemplateUpdateFlags(msg, tf, *noCacheDisk, *noNominalCapacity, set); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.UpdateCloudTemplate(ctx, req(msg))
	if err != nil {
		return err
	}
	t := resp.Msg.Template
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "template": toTemplateJSON(t)})
	}
	fmt.Fprintf(a.stdout, "已更新弹性模板 %s（#%d）\n", t.Name, t.Id)
	return nil
}

func applyTemplateUpdateFlags(msg *apiv1.UpdateCloudTemplateRequest, tf *templateFlags, noCacheDisk, noNominalCapacity bool, set map[string]bool) error {
	if set["provider"] {
		provID, provName, err := parseTargetIDOrName(*tf.provider)
		if err != nil {
			return err
		}
		if provID > 0 {
			msg.ProviderId = new(provID)
		} else {
			msg.ProviderName = new(provName)
		}
	}
	if set["name"] {
		msg.Name = new(*tf.name)
	}
	if set["pool"] {
		msg.Pool = new(*tf.pool)
	}
	if set["scale-mode"] {
		msg.ScaleMode = new(*tf.scaleMode)
	}
	if set["platforms"] {
		msg.Platforms = splitCommaMulti(tf.platforms)
		msg.SetPlatforms = true
	}
	if set["executors"] {
		msg.Executors = splitCommaMulti(tf.executors)
		msg.SetExecutors = true
	}
	if set["cpu"] {
		msg.Cpu = new(*tf.cpu)
	}
	if set["memory-gib"] {
		memBytes, err := parseMemoryGiBBytes(*tf.memoryGiB)
		if err != nil {
			return err
		}
		msg.MemoryBytes = new(memBytes)
	}
	if set["max-jobs"] {
		msg.MaxJobs = new(*tf.maxJobs)
	}
	if err := applyTemplateNominalUpdateFlag(msg, tf, noNominalCapacity, set); err != nil {
		return err
	}
	if set["spot"] {
		msg.Spot = new(*tf.spot)
	}
	if set["hourly-cost-usd"] {
		msg.HourlyCostUsd = new(*tf.hourlyCostUSD)
	}
	if set["os-license-cost"] {
		msg.OsLicensePerVcpuHourlyUsd = new(*tf.osLicenseCostUSD)
	}
	if set["disk-monthly-cost"] {
		msg.DiskGbMonthlyUsd = new(*tf.diskMonthlyCostUSD)
	}
	if set["ephemeral-ip-cost"] {
		msg.EphemeralIpHourlyUsd = new(*tf.ephemeralIPCostUSD)
	}
	if set["min-billing-seconds"] {
		msg.MinBillingSeconds = new(*tf.minBillingSeconds)
	}
	if set["priority"] {
		msg.Priority = new(*tf.priority)
	}
	if set["max-instances"] {
		msg.MaxInstances = new(*tf.maxInstances)
	}
	if set["queue-grace-seconds"] {
		msg.QueueGraceSeconds = new(*tf.queueGraceSec)
	}
	if set["idle-timeout-seconds"] {
		msg.IdleTimeoutSeconds = new(*tf.idleTimeoutSec)
	}
	if set["first-idle-timeout-seconds"] {
		msg.FirstIdleTimeoutSeconds = new(*tf.firstIdleSec)
	}
	if set["fast-idle-timeout"] {
		msg.FastIdleTimeoutSeconds = new(*tf.fastIdleTimeout)
	}
	if set["max-lifetime-seconds"] {
		msg.MaxLifetimeSeconds = new(*tf.maxLifetimeSec)
	}
	if err := applyTemplateCacheDiskUpdateFlags(msg, tf, noCacheDisk, set); err != nil {
		return err
	}
	applyTemplateProviderConfigUpdateFlags(msg, tf, set)
	return nil
}

func applyTemplateNominalUpdateFlag(msg *apiv1.UpdateCloudTemplateRequest, tf *templateFlags, noNominalCapacity bool, set map[string]bool) error {
	if noNominalCapacity && set["nominal-capacity"] {
		return usageErrorf("--nominal-capacity 与 --no-nominal-capacity 不能同时传入")
	}
	if noNominalCapacity {
		msg.NominalCapacity = new(false)
	} else if set["nominal-capacity"] {
		msg.NominalCapacity = new(*tf.nominalCapacity)
	}
	return nil
}

func applyTemplateProviderConfigUpdateFlags(msg *apiv1.UpdateCloudTemplateRequest, tf *templateFlags, set map[string]bool) {
	if set["machine-type"] {
		msg.MachineType = new(*tf.machineType)
	}
	if set["image"] {
		msg.Image = new(*tf.image)
	}
	if set["disk-size-gb"] {
		msg.DiskSizeGb = new(*tf.diskSizeGB)
	}
	if set["disk-type"] {
		msg.DiskType = new(*tf.diskType)
	}
	if set["zones"] {
		msg.Zones = splitCommaMulti(tf.zones)
		msg.SetZones = true
	}
	if set["external-ip"] {
		msg.ExternalIp = new(*tf.externalIP)
	}
	if set["network-tier"] {
		msg.NetworkTier = new(*tf.networkTier)
	}
	if set["runner-download-url"] {
		msg.RunnerDownloadUrl = new(*tf.runnerDownloadURL)
	}
	if set["startup-extra"] {
		msg.StartupExtra = new(*tf.startupExtra)
	}
	if set["network-tags"] {
		msg.NetworkTags = splitCommaMulti(tf.networkTags)
		msg.SetNetworkTags = true
	}
}

func applyTemplateCacheDiskUpdateFlags(msg *apiv1.UpdateCloudTemplateRequest, tf *templateFlags, noCacheDisk bool, set map[string]bool) error {
	if set["cache-disk"] && set["no-cache-disk"] {
		return usageErrorf("不能同时指定 --cache-disk 与 --no-cache-disk")
	}
	if set["cache-disk"] {
		msg.CacheDiskEnabled = new(*tf.cacheDisk)
	} else if set["no-cache-disk"] {
		msg.CacheDiskEnabled = new(!noCacheDisk)
	}
	if set["cache-disk-size-gb"] {
		enabled := msg.CacheDiskEnabled != nil && *msg.CacheDiskEnabled
		if err := validateCacheDiskSizeFlag(*tf.cacheDiskSizeGB, enabled, msg.CacheDiskEnabled != nil); err != nil {
			return err
		}
		msg.CacheDiskSizeGb = new(*tf.cacheDiskSizeGB)
	}
	if set["cache-disk-type"] {
		if err := validateCacheDiskTypeFlag(*tf.cacheDiskType); err != nil {
			return err
		}
		msg.CacheDiskType = new(*tf.cacheDiskType)
	}
	return nil
}

func (a *app) cloudTemplateSetMode(ctx context.Context, args []string) error {
	fs := newFlags("cloud template set-mode")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 2, "cloud template set-mode ID|NAME off|missing_only|auto"); err != nil {
		return err
	}
	id, name, err := parseTargetIDOrName(pos[0])
	if err != nil {
		return err
	}
	mode := strings.TrimSpace(pos[1])
	if mode != "off" && mode != "missing_only" && mode != "auto" {
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("无效的扩容模式 %q", mode),
			Candidates: []string{"off", "missing_only", "auto"},
			NextSteps:  []string{fmt.Sprintf("kiln cloud template set-mode %s auto", pos[0])},
			ExitCode:   exitUsage,
		}
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SetCloudTemplateScaleMode(ctx, req(&apiv1.SetCloudTemplateScaleModeRequest{
		Id: id, Name: name, ScaleMode: mode,
	}))
	if err != nil {
		return err
	}
	t := resp.Msg.Template
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "template": toTemplateJSON(t)})
	}
	fmt.Fprintf(a.stdout, "已将模板 %s 的扩容模式设为 %s\n", t.Name, t.ScaleMode)
	return nil
}

func (a *app) cloudTemplateDelete(ctx context.Context, args []string) error {
	fs := newFlags("cloud template delete")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud template delete ID|NAME"); err != nil {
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
	resp, err := cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: id, Name: name}))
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
	fmt.Fprintf(a.stdout, "已删除弹性模板 %s（#%d）\n", resp.Msg.Name, resp.Msg.Id)
	return nil
}
