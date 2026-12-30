package autoscale

import (
	"encoding/json"
	"strings"
)

const (
	// DefaultMinBillingSeconds 是云端实例的默认最低计费时长（秒，如 GCP 1 分钟最低计费）。
	DefaultMinBillingSeconds = 60
	secondsPerHour           = 3600.0
	hoursPerMonth            = 30.0 * 24.0
	secondsPerMonth          = 30.0 * 86400.0
)

// InstanceCostSpec 是计算单台云实例拆项费用所需的不可变单价与规格快照。
type InstanceCostSpec struct {
	HourlyCostUSD             float64
	CPU                       float64
	BootDiskSizeGB            int
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
}

// CostBreakdown 是实例拆项核算后的计费秒数与各项估算费用（美元）。
type CostBreakdown struct {
	BilledSeconds int64
	ComputeUSD    float64
	LicenseUSD    float64
	DiskUSD       float64
	IPUSD         float64
	TotalUSD      float64
}

// EstimateInstanceCost 按实例单价快照与运行时长计算拆项费用；runtimeSec <= 0 时返回零值。
func EstimateInstanceCost(spec InstanceCostSpec, runtimeSec int64) CostBreakdown {
	if runtimeSec <= 0 {
		return CostBreakdown{}
	}
	billedSec := max(runtimeSec, int64(max(spec.MinBillingSeconds, 0)))
	billedHours := float64(billedSec) / secondsPerHour
	compute := max(spec.HourlyCostUSD, 0) * billedHours
	license := max(spec.CPU, 0) * max(spec.OSLicensePerVCPUHourlyUSD, 0) * billedHours
	disk := float64(max(spec.BootDiskSizeGB, 0)) * max(spec.DiskGBMonthlyUSD, 0) * float64(billedSec) / secondsPerMonth
	ip := max(spec.EphemeralIPHourlyUSD, 0) * billedHours
	return CostBreakdown{
		BilledSeconds: billedSec,
		ComputeUSD:    compute,
		LicenseUSD:    license,
		DiskUSD:       disk,
		IPUSD:         ip,
		TotalUSD:      compute + license + disk + ip,
	}
}

// EstimateCacheDiskCost 按缓存数据盘容量、月单价与存活时长计算存盘费用（美元）。
func EstimateCacheDiskCost(sizeGB int, diskGBMonthlyUSD float64, lifetimeSec int64) float64 {
	if sizeGB <= 0 || diskGBMonthlyUSD <= 0 || lifetimeSec <= 0 {
		return 0
	}
	return float64(sizeGB) * diskGBMonthlyUSD * float64(lifetimeSec) / secondsPerMonth
}

// parseTemplateBootDiskSizeGB 从模板 provider_config JSON 中读取系统盘容量（disk_size_gb），未配置或非正数时返回 0。
func parseTemplateBootDiskSizeGB(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var cfg struct {
		DiskSizeGB int `json:"disk_size_gb"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.DiskSizeGB <= 0 {
		return 0
	}
	return cfg.DiskSizeGB
}

// parseTemplateMachineSpec 从模板 provider_config JSON 读取 machine_type，未配置时回退至模板名称。
func parseTemplateMachineSpec(raw json.RawMessage, fallbackName string) string {
	if len(raw) > 0 {
		var cfg struct {
			MachineType string `json:"machine_type"`
		}
		if err := json.Unmarshal(raw, &cfg); err == nil {
			if mt := strings.TrimSpace(cfg.MachineType); mt != "" {
				return mt
			}
		}
	}
	return strings.TrimSpace(fallbackName)
}
