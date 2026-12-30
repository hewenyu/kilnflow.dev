package admin

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func validateTemplateFields(in autoscale.TemplateInput) error {
	if strings.TrimSpace(in.Name) == "" {
		return invalid(errors.New("请填写模板名称"))
	}
	if !ValidScaleMode(in.ScaleMode) {
		return invalid(errors.New("扩容模式必须是 off、missing_only 或 auto"))
	}
	if len(in.Platforms) == 0 {
		return invalid(errors.New("请至少填写一个目标平台"))
	}
	if len(in.Executors) == 0 {
		return invalid(errors.New("请至少填写一个执行器"))
	}
	for _, p := range in.Platforms {
		if !workflow.ValidPlatform(p) {
			return invalid(fmt.Errorf("目标平台 %q 不是已知平台（例如 linux/amd64、linux/arm64、windows/amd64）", p))
		}
	}
	if len(in.Platforms) > 1 {
		if !slices.Contains(in.Executors, string(workflow.ExecutorOCI)) {
			return invalid(errors.New("未启用 oci 执行器时模板只能声明单个目标平台"))
		}
		for _, extra := range in.Platforms[1:] {
			if !strings.HasPrefix(extra, "linux/") {
				return invalid(fmt.Errorf("多平台模板的附加平台 %q 必须为 linux/*（供 oci 执行器使用）", extra))
			}
		}
	}
	if math.IsNaN(in.CPU) || math.IsInf(in.CPU, 0) || in.CPU <= 0 {
		return invalid(errors.New("CPU 核数必须大于 0"))
	}
	if in.MemoryBytes <= 0 {
		return invalid(errors.New("内存规格必须大于 0"))
	}
	if err := validateTemplatePricingFields(in); err != nil {
		return err
	}
	if in.MaxJobs < 1 {
		return invalid(errors.New("max_jobs 必须是不少于 1 的整数"))
	}
	if in.NominalCapacity && in.MaxJobs != 1 {
		return invalid(errors.New("仅独占模板（max_jobs = 1）支持按标称套餐匹配容量"))
	}
	if in.MaxInstances < 0 {
		return invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}
	if in.QueueGraceSeconds < 0 {
		return invalid(errors.New("queue_grace_seconds 必须是不少于 0 的整数"))
	}
	if in.IdleTimeoutSeconds < MinIdleTimeoutSec {
		return invalid(fmt.Errorf("idle_timeout_seconds 必须是不少于 %d 的整数", MinIdleTimeoutSec))
	}
	if in.FirstIdleTimeoutSeconds < MinIdleTimeoutSec {
		return invalid(fmt.Errorf("first_idle_timeout_seconds 必须是不少于 %d 的整数", MinIdleTimeoutSec))
	}
	if in.FastIdleTimeoutSeconds != 0 {
		if in.FastIdleTimeoutSeconds < MinFastIdleTimeoutSec {
			return invalid(fmt.Errorf("fast_idle_timeout_seconds 必须为 0 或不少于 %d 的整数", MinFastIdleTimeoutSec))
		}
		if in.FastIdleTimeoutSeconds > in.IdleTimeoutSeconds {
			return invalid(fmt.Errorf("fast_idle_timeout_seconds（%d）不能大于 idle_timeout_seconds（%d）", in.FastIdleTimeoutSeconds, in.IdleTimeoutSeconds))
		}
	}
	if in.MaxLifetimeSeconds < MinMaxLifetimeSec {
		return invalid(fmt.Errorf("max_lifetime_seconds 必须是不少于 %d 的整数", MinMaxLifetimeSec))
	}
	return validateTemplateCacheDiskFields(in.CacheDiskEnabled, in.CacheDiskSizeGB)
}

func validateTemplatePricingFields(in autoscale.TemplateInput) error {
	for _, p := range []struct {
		name string
		val  float64
	}{
		{"hourly_cost_usd", in.HourlyCostUSD},
		{"os_license_per_vcpu_hourly_usd", in.OSLicensePerVCPUHourlyUSD},
		{"disk_gb_monthly_usd", in.DiskGBMonthlyUSD},
		{"ephemeral_ip_hourly_usd", in.EphemeralIPHourlyUSD},
	} {
		if math.IsNaN(p.val) || math.IsInf(p.val, 0) || p.val < 0 {
			return invalid(fmt.Errorf("%s 不能为负数", p.name))
		}
	}
	if in.MinBillingSeconds < 0 {
		return invalid(errors.New("min_billing_seconds 必须是不少于 0 的整数"))
	}
	return nil
}

func validateTemplateCacheDiskFields(enabled bool, sizeGB int) error {
	if sizeGB < 0 {
		return invalid(errors.New("cache_disk_size_gb 不能为负数"))
	}
	if enabled {
		if sizeGB < MinTemplateCacheDiskSizeGB || sizeGB > MaxTemplateCacheDiskSizeGB {
			return invalid(fmt.Errorf("启用缓存数据盘时 cache_disk_size_gb 必须在 %d 到 %d GB 之间", MinTemplateCacheDiskSizeGB, MaxTemplateCacheDiskSizeGB))
		}
		return nil
	}
	if sizeGB != 0 && (sizeGB < MinTemplateCacheDiskSizeGB || sizeGB > MaxTemplateCacheDiskSizeGB) {
		return invalid(fmt.Errorf("cache_disk_size_gb 必须为 0 或在 %d 到 %d GB 之间", MinTemplateCacheDiskSizeGB, MaxTemplateCacheDiskSizeGB))
	}
	return nil
}

func validateAndNormalizeTemplateConfig(kind string, drv cloud.Driver, tplCfg gcp.TemplateConfig) ([]byte, error) {
	cfgJSON, err := json.Marshal(tplCfg)
	if err != nil {
		return nil, err
	}
	if kind == string(cloud.KindGCP) {
		parsed, perr := gcp.ParseTemplateConfig(cfgJSON)
		if perr != nil {
			return nil, invalid(perr)
		}
		cfgJSON, err = json.Marshal(parsed)
		if err != nil {
			return nil, err
		}
	}
	if err := drv.ValidateTemplateConfig(cfgJSON); err != nil {
		return nil, invalid(err)
	}
	return cfgJSON, nil
}

func defaultFastIdleTimeoutSec(platforms []string, idleTimeoutSec int) int {
	def := DefaultTemplateFastIdleSec
	for _, p := range platforms {
		if strings.HasPrefix(p, "windows/") {
			def = DefaultTemplateWindowsFastIdleSec
			break
		}
	}
	if idleTimeoutSec > 0 && def > idleTimeoutSec {
		return idleTimeoutSec
	}
	return def
}

func normalizeNetworkTier(raw string) (string, error) {
	tier := strings.ToUpper(strings.TrimSpace(raw))
	if tier == "" {
		return gcp.NetworkTierStandard, nil
	}
	if !ValidNetworkTier(tier) {
		return "", invalid(fmt.Errorf("network_tier 必须是 %s 或 %s", gcp.NetworkTierStandard, gcp.NetworkTierPremium))
	}
	return tier, nil
}

func applyTemplateInputPatch(in *autoscale.TemplateInput, p UpdateCloudTemplateParams) {
	if p.Name != nil {
		in.Name = strings.TrimSpace(*p.Name)
	}
	if p.Pool != nil {
		in.Pool = cmp.Or(strings.TrimSpace(*p.Pool), store.DefaultPool)
	}
	if p.ScaleMode != nil {
		in.ScaleMode = *p.ScaleMode
	}
	if p.SetPlatforms {
		in.Platforms = cleanStringList(p.Platforms)
	}
	if p.SetExecutors {
		in.Executors = cleanStringList(p.Executors)
	}
	if p.CPU != nil {
		in.CPU = *p.CPU
	}
	if p.MemoryBytes != nil {
		in.MemoryBytes = *p.MemoryBytes
	}
	if p.MaxJobs != nil {
		in.MaxJobs = *p.MaxJobs
	}
	if p.NominalCapacity != nil {
		in.NominalCapacity = *p.NominalCapacity
	}
	if p.Spot != nil {
		in.Spot = *p.Spot
	}
	if p.HourlyCostUSD != nil {
		in.HourlyCostUSD = *p.HourlyCostUSD
	}
	if p.OSLicensePerVCPUHourlyUSD != nil {
		in.OSLicensePerVCPUHourlyUSD = *p.OSLicensePerVCPUHourlyUSD
	}
	if p.DiskGBMonthlyUSD != nil {
		in.DiskGBMonthlyUSD = *p.DiskGBMonthlyUSD
	}
	if p.EphemeralIPHourlyUSD != nil {
		in.EphemeralIPHourlyUSD = *p.EphemeralIPHourlyUSD
	}
	if p.MinBillingSeconds != nil {
		in.MinBillingSeconds = *p.MinBillingSeconds
	}
	if p.Priority != nil {
		in.Priority = *p.Priority
	}
	if p.MaxInstances != nil {
		in.MaxInstances = *p.MaxInstances
	}
	if p.QueueGraceSeconds != nil {
		in.QueueGraceSeconds = *p.QueueGraceSeconds
	}
	if p.IdleTimeoutSeconds != nil {
		in.IdleTimeoutSeconds = *p.IdleTimeoutSeconds
	}
	if p.FirstIdleTimeoutSeconds != nil {
		in.FirstIdleTimeoutSeconds = *p.FirstIdleTimeoutSeconds
	}
	if p.FastIdleTimeoutSeconds != nil {
		in.FastIdleTimeoutSeconds = *p.FastIdleTimeoutSeconds
	}
	if p.MaxLifetimeSeconds != nil {
		in.MaxLifetimeSeconds = *p.MaxLifetimeSeconds
	}
	if p.CacheDiskEnabled != nil {
		in.CacheDiskEnabled = *p.CacheDiskEnabled
	}
	if p.CacheDiskSizeGB != nil {
		in.CacheDiskSizeGB = *p.CacheDiskSizeGB
	} else if in.CacheDiskEnabled && in.CacheDiskSizeGB == 0 {
		in.CacheDiskSizeGB = DefaultTemplateCacheDiskSizeGB
	}
}

func applyTemplateConfigPatch(cfg *gcp.TemplateConfig, p UpdateCloudTemplateParams) error {
	if p.MachineType != nil {
		cfg.MachineType = strings.TrimSpace(*p.MachineType)
	}
	if p.Image != nil {
		cfg.Image = strings.TrimSpace(*p.Image)
	}
	if p.DiskSizeGB != nil {
		if *p.DiskSizeGB == 0 {
			cfg.DiskSizeGB = DefaultTemplateDiskSizeGB
		} else {
			cfg.DiskSizeGB = *p.DiskSizeGB
		}
	}
	if p.DiskType != nil {
		cfg.DiskType = cmp.Or(strings.TrimSpace(*p.DiskType), DefaultTemplateDiskType)
	}
	if p.CacheDiskType != nil {
		cfg.CacheDiskType = *p.CacheDiskType
	}
	if p.SetZones {
		cfg.Zones = cleanStringList(p.Zones)
	}
	if p.ExternalIP != nil {
		cfg.ExternalIP = new(*p.ExternalIP)
	}
	if p.NetworkTier != nil {
		tier, err := normalizeNetworkTier(*p.NetworkTier)
		if err != nil {
			return err
		}
		cfg.NetworkTier = tier
	}
	if p.RunnerDownloadURL != nil {
		cfg.RunnerDownloadURL = strings.TrimSpace(*p.RunnerDownloadURL)
	}
	if p.StartupExtra != nil {
		cfg.StartupExtra = *p.StartupExtra
	}
	if p.SetNetworkTags {
		cfg.NetworkTags = cleanStringList(p.NetworkTags)
	}
	return nil
}
