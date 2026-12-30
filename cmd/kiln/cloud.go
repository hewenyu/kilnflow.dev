package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

const cloudUsage = `用法：kiln cloud <子命令> [参数] [--json]

全局控制
  cloud status                              查看弹性扩容配置就绪状态、全局开关、扩容策略与当月汇总
  cloud enable                              开启全局弹性扩容开关
  cloud disable                             关闭全局弹性扩容开关
  cloud policy [set frugal|balanced|fast]   查看或切换全局弹性扩容策略（frugal / balanced / fast）
  cloud replay [--days 14] [--policies frugal,balanced,fast] [--idle 30,60,180]
                                            基于历史负载离线回放对比各策略的成本、利用率与排队/完成延迟

云账号管理
  cloud provider list                       列出全部云账号（脱敏）
  cloud provider get ID|NAME                查看单个云账号详情
  cloud provider create --name NAME --project-id PROJECT [--kind gcp] [--max-instances N]
                        [--network NET] [--subnetwork SUBNET] [--cluster-tag TAG]
                        [--vm-service-account EMAIL] [--enabled=true|false]
                        [--auth-mode service_account_key|wif_oidc]
                        [--wif-audience AUD --impersonate-sa SA [--wif-subject SUB]]
                        [--credentials-file PATH|-] [--validate]
                                            创建云账号（SA 凭据从 stdin 或文件读取；wif_oidc 为无密钥模式）
  cloud provider update ID|NAME [--name NEW] [--project-id P] [--network NET] [--subnetwork SUB]
                        [--cluster-tag TAG] [--vm-service-account EMAIL] [--max-instances N]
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

GCP 无交互导入
  cloud gcp import --from-gcloud [--dry-run] [--configuration CFG] [--project P] [--region R] [--zone Z]
                   [--network NET] [--subnet SUB] [--service-account SA] [--name NAME]
                   [--cluster-tag TAG] [--max-instances N] [--wif-pool POOL] [--wif-provider PROV]
                   [--wif-audience AUD] [--wif-subject SUB] [--auth-mode wif_oidc|service_account_key]
                   [--credentials-file PATH|-]
                                            从本机 gcloud 只读发现配置、检查前置条件并幂等导入 GCP 云账号

弹性模板管理
  cloud template list [--provider ID|NAME]  列出全部或指定云账号下的弹性模板
  cloud template get ID|NAME                查看单个弹性模板详情
  cloud template create --provider ID|NAME --name NAME --platforms P --executors E
                        --cpu N --memory-gib N --machine-type T --image IMG --zones Z
                        [--nominal-capacity]
                        [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
                        [--os-license-cost N] [--disk-monthly-cost N] [--ephemeral-ip-cost N]
                        [--min-billing-seconds N]
                        [--cache-disk] [--cache-disk-size-gb N] [--cache-disk-type TYPE] [...]
                                            创建弹性规格模板
  cloud template update ID|NAME [--nominal-capacity | --no-nominal-capacity]
                        [--fast-idle-timeout N] [--network-tier STANDARD|PREMIUM]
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
  cloud disk list [--all] [--template NAME] [-n 100]
                                            列出活跃缓存数据盘（--all 查看含终态记录）
  cloud disk delete NAME                    请求删除闲置缓存数据盘
  cloud usage [--month YYYY-MM]             查看月度用量明细与当月汇总
`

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

const cloudPolicyUsage = `用法：kiln cloud policy [set frugal|balanced|fast] [--json]

  cloud policy                              查看当前全局弹性扩容策略
  cloud policy set frugal|balanced|fast     切换全局弹性扩容策略（省钱 / 均衡 / 极速）
`

const (
	bytesPerGiB            = 1 << 30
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

type cloudMonthSummaryJSON struct {
	Month             string  `json:"month"`
	ActiveInstances   int32   `json:"active_instances"`
	BootingInstances  int32   `json:"booting_instances"`
	Launches          int32   `json:"launches"`
	Preemptions       int32   `json:"preemptions"`
	RuntimeSeconds    int64   `json:"runtime_seconds"`
	ExecSeconds       int64   `json:"exec_seconds"`
	ExecEfficiencyPct float64 `json:"exec_efficiency_pct"`
	ComputeCostUSD    float64 `json:"compute_cost_usd"`
	LicenseCostUSD    float64 `json:"license_cost_usd"`
	DiskCostUSD       float64 `json:"disk_cost_usd"`
	IPCostUSD         float64 `json:"ip_cost_usd"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd"`
}

type cloudProviderJSON struct {
	ID                        int64  `json:"id"`
	Name                      string `json:"name"`
	Kind                      string `json:"kind"`
	AuthMode                  string `json:"auth_mode"`
	Enabled                   bool   `json:"enabled"`
	MaxInstances              int32  `json:"max_instances"`
	ProjectID                 string `json:"project_id"`
	Network                   string `json:"network"`
	Subnetwork                string `json:"subnetwork"`
	ClusterTag                string `json:"cluster_tag"`
	VMServiceAccountEmail     string `json:"vm_service_account_email"`
	WIFAudience               string `json:"wif_audience,omitempty"`
	ImpersonateServiceAccount string `json:"impersonate_service_account,omitempty"`
	WIFSubject                string `json:"wif_subject,omitempty"`
	HasCredentials            bool   `json:"has_credentials"`
	CredentialsHint           string `json:"credentials_hint"`
	LastError                 string `json:"last_error"`
	LastCheckedAt             int64  `json:"last_checked_at"`
	CreatedAt                 int64  `json:"created_at"`
	UpdatedAt                 int64  `json:"updated_at"`
}

type cloudOIDCKeyJSON struct {
	Kid       string `json:"kid"`
	Alg       string `json:"alg"`
	State     string `json:"state"`
	CreatedAt int64  `json:"created_at"`
	RotatedAt int64  `json:"rotated_at"`
	ExpiresAt int64  `json:"expires_at"`
}

type cloudOIDCInfoJSON struct {
	IssuerURI     string             `json:"issuer_uri"`
	JWKSURI       string             `json:"jwks_uri"`
	HTTPSReady    bool               `json:"https_ready"`
	Initialized   bool               `json:"initialized"`
	ActiveKid     string             `json:"active_kid"`
	SubjectPrefix string             `json:"subject_prefix"`
	JWKSJSON      string             `json:"jwks_json,omitempty"`
	Keys          []cloudOIDCKeyJSON `json:"keys"`
}

type cloudConnectionCheckJSON struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type cloudConnectionReportJSON struct {
	OK           bool                       `json:"ok"`
	AuthMode     string                     `json:"auth_mode,omitempty"`
	Identity     string                     `json:"identity,omitempty"`
	Checks       []cloudConnectionCheckJSON `json:"checks"`
	Verified     []string                   `json:"verified"`
	Unverified   []string                   `json:"unverified"`
	ErrorMessage string                     `json:"error_message,omitempty"`
}

type cloudTemplateJSON struct {
	ID                        int64    `json:"id"`
	ProviderID                int64    `json:"provider_id"`
	ProviderName              string   `json:"provider_name"`
	ProviderKind              string   `json:"provider_kind"`
	Name                      string   `json:"name"`
	Pool                      string   `json:"pool"`
	ScaleMode                 string   `json:"scale_mode"`
	Platforms                 []string `json:"platforms"`
	Executors                 []string `json:"executors"`
	CPU                       float64  `json:"cpu"`
	MemoryBytes               int64    `json:"memory_bytes"`
	MemoryGiB                 float64  `json:"memory_gib"`
	SchedulableMemoryGiB      float64  `json:"schedulable_memory_gib"`
	MaxJobs                   int32    `json:"max_jobs"`
	NominalCapacity           bool     `json:"nominal_capacity"`
	Spot                      bool     `json:"spot"`
	HourlyCostUSD             float64  `json:"hourly_cost_usd"`
	OSLicensePerVCPUHourlyUSD float64  `json:"os_license_per_vcpu_hourly_usd"`
	DiskGBMonthlyUSD          float64  `json:"disk_gb_monthly_usd"`
	EphemeralIPHourlyUSD      float64  `json:"ephemeral_ip_hourly_usd"`
	MinBillingSeconds         int32    `json:"min_billing_seconds"`
	Priority                  int32    `json:"priority"`
	MaxInstances              int32    `json:"max_instances"`
	QueueGraceSeconds         int32    `json:"queue_grace_seconds"`
	IdleTimeoutSeconds        int32    `json:"idle_timeout_seconds"`
	FirstIdleTimeoutSeconds   int32    `json:"first_idle_timeout_seconds"`
	FastIdleTimeoutSeconds    int32    `json:"fast_idle_timeout_seconds"`
	MaxLifetimeSeconds        int32    `json:"max_lifetime_seconds"`
	MachineType               string   `json:"machine_type"`
	Image                     string   `json:"image"`
	DiskSizeGB                int64    `json:"disk_size_gb"`
	DiskType                  string   `json:"disk_type"`
	CacheDiskEnabled          bool     `json:"cache_disk_enabled"`
	CacheDiskSizeGB           int32    `json:"cache_disk_size_gb"`
	CacheDiskType             string   `json:"cache_disk_type"`
	Zones                     []string `json:"zones"`
	ExternalIP                bool     `json:"external_ip"`
	NetworkTier               string   `json:"network_tier"`
	RunnerDownloadURL         string   `json:"runner_download_url"`
	StartupExtra              string   `json:"startup_extra"`
	NetworkTags               []string `json:"network_tags"`
	CooldownUntil             int64    `json:"cooldown_until"`
	LastError                 string   `json:"last_error"`
	CreatedAt                 int64    `json:"created_at"`
	UpdatedAt                 int64    `json:"updated_at"`
}

type cloudInstanceJSON struct {
	ID                int64   `json:"id"`
	ProviderID        int64   `json:"provider_id"`
	ProviderName      string  `json:"provider_name"`
	ProviderKind      string  `json:"provider_kind"`
	TemplateID        int64   `json:"template_id"`
	TemplateName      string  `json:"template_name"`
	Name              string  `json:"name"`
	Zone              string  `json:"zone"`
	ProviderRef       string  `json:"provider_ref"`
	RunnerID          int64   `json:"runner_id"`
	CacheDiskID       int64   `json:"cache_disk_id"`
	CacheDiskName     string  `json:"cache_disk_name"`
	State             string  `json:"state"`
	Spot              bool    `json:"spot"`
	HourlyCostUSD     float64 `json:"hourly_cost_usd"`
	TriggerReason     string  `json:"trigger_reason"`
	TerminationReason string  `json:"termination_reason"`
	JobsExecuted      int32   `json:"jobs_executed"`
	CreatedAt         int64   `json:"created_at"`
	BootedAt          int64   `json:"booted_at"`
	TerminatedAt      int64   `json:"terminated_at"`
	LastError         string  `json:"last_error"`
}

type cloudCacheDiskJSON struct {
	ID                   int64  `json:"id"`
	ProviderID           int64  `json:"provider_id"`
	ProviderName         string `json:"provider_name"`
	ProviderKind         string `json:"provider_kind"`
	TemplateID           int64  `json:"template_id"`
	TemplateName         string `json:"template_name"`
	Name                 string `json:"name"`
	Zone                 string `json:"zone"`
	ProviderRef          string `json:"provider_ref"`
	SizeGB               int32  `json:"size_gb"`
	DiskType             string `json:"disk_type"`
	State                string `json:"state"`
	AttachedInstanceID   int64  `json:"attached_instance_id"`
	AttachedInstanceName string `json:"attached_instance_name"`
	BootFailures         int32  `json:"boot_failures"`
	CooldownUntil        int64  `json:"cooldown_until"`
	LastUsedAt           int64  `json:"last_used_at"`
	CreatedAt            int64  `json:"created_at"`
	DeletedAt            int64  `json:"deleted_at"`
	LastError            string `json:"last_error"`
}

type cloudUsageRowJSON struct {
	Month             string  `json:"month"`
	ProviderKind      string  `json:"provider_kind"`
	ProviderName      string  `json:"provider_name"`
	TemplateName      string  `json:"template_name"`
	Spot              bool    `json:"spot"`
	Launches          int32   `json:"launches"`
	Failures          int32   `json:"failures"`
	Preemptions       int32   `json:"preemptions"`
	JobsExecuted      int32   `json:"jobs_executed"`
	RuntimeSeconds    int64   `json:"runtime_seconds"`
	ExecSeconds       int64   `json:"exec_seconds"`
	ExecEfficiencyPct float64 `json:"exec_efficiency_pct"`
	ComputeCostUSD    float64 `json:"compute_cost_usd"`
	LicenseCostUSD    float64 `json:"license_cost_usd"`
	DiskCostUSD       float64 `json:"disk_cost_usd"`
	IPCostUSD         float64 `json:"ip_cost_usd"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd"`
	UpdatedAt         int64   `json:"updated_at"`
}

func execEfficiencyPct(execSec, runtimeSec int64) float64 {
	if runtimeSec <= 0 || execSec <= 0 {
		return 0
	}
	return math.Round(float64(execSec)*10000/float64(runtimeSec)) / 100
}

func formatExecEfficiency(execSec, runtimeSec int64) string {
	if runtimeSec <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", float64(max(execSec, 0))*100/float64(runtimeSec))
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func toMonthSummaryJSON(m *apiv1.CloudMonthSummary) cloudMonthSummaryJSON {
	if m == nil {
		return cloudMonthSummaryJSON{}
	}
	return cloudMonthSummaryJSON{
		Month:             m.Month,
		ActiveInstances:   m.ActiveInstances,
		BootingInstances:  m.BootingInstances,
		Launches:          m.Launches,
		Preemptions:       m.Preemptions,
		RuntimeSeconds:    m.RuntimeSeconds,
		ExecSeconds:       m.ExecSeconds,
		ExecEfficiencyPct: execEfficiencyPct(m.ExecSeconds, m.RuntimeSeconds),
		ComputeCostUSD:    m.ComputeCostUsd,
		LicenseCostUSD:    m.LicenseCostUsd,
		DiskCostUSD:       m.DiskCostUsd,
		IPCostUSD:         m.IpCostUsd,
		EstimatedCostUSD:  m.EstimatedCostUsd,
	}
}

func toProviderJSON(p *apiv1.CloudProvider) cloudProviderJSON {
	if p == nil {
		return cloudProviderJSON{}
	}
	return cloudProviderJSON{
		ID:                        p.Id,
		Name:                      p.Name,
		Kind:                      p.Kind,
		AuthMode:                  p.AuthMode,
		Enabled:                   p.Enabled,
		MaxInstances:              p.MaxInstances,
		ProjectID:                 p.ProjectId,
		Network:                   p.Network,
		Subnetwork:                p.Subnetwork,
		ClusterTag:                p.ClusterTag,
		VMServiceAccountEmail:     p.VmServiceAccountEmail,
		WIFAudience:               p.WifAudience,
		ImpersonateServiceAccount: p.ImpersonateServiceAccount,
		WIFSubject:                p.WifSubject,
		HasCredentials:            p.HasCredentials,
		CredentialsHint:           p.CredentialsHint,
		LastError:                 p.LastError,
		LastCheckedAt:             p.LastCheckedAt,
		CreatedAt:                 p.CreatedAt,
		UpdatedAt:                 p.UpdatedAt,
	}
}

func toOIDCInfoJSON(info *apiv1.CloudOIDCInfo) cloudOIDCInfoJSON {
	if info == nil {
		return cloudOIDCInfoJSON{Keys: []cloudOIDCKeyJSON{}}
	}
	keys := make([]cloudOIDCKeyJSON, 0, len(info.Keys))
	for _, k := range info.Keys {
		keys = append(keys, cloudOIDCKeyJSON{
			Kid:       k.Kid,
			Alg:       k.Alg,
			State:     k.State,
			CreatedAt: k.CreatedAt,
			RotatedAt: k.RotatedAt,
			ExpiresAt: k.ExpiresAt,
		})
	}
	return cloudOIDCInfoJSON{
		IssuerURI:     info.IssuerUri,
		JWKSURI:       info.JwksUri,
		HTTPSReady:    info.HttpsReady,
		Initialized:   info.Initialized,
		ActiveKid:     info.ActiveKid,
		SubjectPrefix: info.SubjectPrefix,
		JWKSJSON:      info.JwksJson,
		Keys:          keys,
	}
}

func toReportJSON(r *apiv1.CloudConnectionReport) cloudConnectionReportJSON {
	if r == nil {
		return cloudConnectionReportJSON{Checks: []cloudConnectionCheckJSON{}, Verified: []string{}, Unverified: []string{}}
	}
	checks := make([]cloudConnectionCheckJSON, 0, len(r.Checks))
	for _, c := range r.Checks {
		checks = append(checks, cloudConnectionCheckJSON{Name: c.Name, Status: c.Status, Message: c.Message})
	}
	return cloudConnectionReportJSON{
		OK:           r.Ok,
		AuthMode:     r.AuthMode,
		Identity:     r.Identity,
		Checks:       checks,
		Verified:     nonNilSlice(r.Verified),
		Unverified:   nonNilSlice(r.Unverified),
		ErrorMessage: r.ErrorMessage,
	}
}

func templateSchedulableMemoryBytes(memBytes int64, maxJobs int32, nominal bool) int64 {
	if !nominal || maxJobs != 1 || memBytes <= 0 {
		return memBytes
	}
	const (
		nominalSimReserveMax = 512 << 20
		nominalSimReserveDiv = 16
	)
	deduct := min(int64(nominalSimReserveMax), memBytes/nominalSimReserveDiv)
	return max(memBytes-deduct, 0)
}

func formatCompactNumber(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func toTemplateJSON(t *apiv1.CloudTemplate) cloudTemplateJSON {
	if t == nil {
		return cloudTemplateJSON{Platforms: []string{}, Executors: []string{}, Zones: []string{}, NetworkTags: []string{}}
	}
	schedMem := templateSchedulableMemoryBytes(t.MemoryBytes, t.MaxJobs, t.NominalCapacity)
	return cloudTemplateJSON{
		ID:                        t.Id,
		ProviderID:                t.ProviderId,
		ProviderName:              t.ProviderName,
		ProviderKind:              t.ProviderKind,
		Name:                      t.Name,
		Pool:                      t.Pool,
		ScaleMode:                 t.ScaleMode,
		Platforms:                 nonNilSlice(t.Platforms),
		Executors:                 nonNilSlice(t.Executors),
		CPU:                       t.Cpu,
		MemoryBytes:               t.MemoryBytes,
		MemoryGiB:                 float64(t.MemoryBytes) / float64(bytesPerGiB),
		SchedulableMemoryGiB:      float64(schedMem) / float64(bytesPerGiB),
		MaxJobs:                   t.MaxJobs,
		NominalCapacity:           t.NominalCapacity,
		Spot:                      t.Spot,
		HourlyCostUSD:             t.HourlyCostUsd,
		OSLicensePerVCPUHourlyUSD: t.OsLicensePerVcpuHourlyUsd,
		DiskGBMonthlyUSD:          t.DiskGbMonthlyUsd,
		EphemeralIPHourlyUSD:      t.EphemeralIpHourlyUsd,
		MinBillingSeconds:         t.MinBillingSeconds,
		Priority:                  t.Priority,
		MaxInstances:              t.MaxInstances,
		QueueGraceSeconds:         t.QueueGraceSeconds,
		IdleTimeoutSeconds:        t.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds:   t.FirstIdleTimeoutSeconds,
		FastIdleTimeoutSeconds:    t.FastIdleTimeoutSeconds,
		MaxLifetimeSeconds:        t.MaxLifetimeSeconds,
		MachineType:               t.MachineType,
		Image:                     t.Image,
		DiskSizeGB:                t.DiskSizeGb,
		DiskType:                  t.DiskType,
		CacheDiskEnabled:          t.CacheDiskEnabled,
		CacheDiskSizeGB:           t.CacheDiskSizeGb,
		CacheDiskType:             t.CacheDiskType,
		Zones:                     nonNilSlice(t.Zones),
		ExternalIP:                t.ExternalIp,
		NetworkTier:               t.NetworkTier,
		RunnerDownloadURL:         t.RunnerDownloadUrl,
		StartupExtra:              t.StartupExtra,
		NetworkTags:               nonNilSlice(t.NetworkTags),
		CooldownUntil:             t.CooldownUntil,
		LastError:                 t.LastError,
		CreatedAt:                 t.CreatedAt,
		UpdatedAt:                 t.UpdatedAt,
	}
}

func toInstanceJSON(i *apiv1.CloudInstance) cloudInstanceJSON {
	if i == nil {
		return cloudInstanceJSON{}
	}
	return cloudInstanceJSON{
		ID:                i.Id,
		ProviderID:        i.ProviderId,
		ProviderName:      i.ProviderName,
		ProviderKind:      i.ProviderKind,
		TemplateID:        i.TemplateId,
		TemplateName:      i.TemplateName,
		Name:              i.Name,
		Zone:              i.Zone,
		ProviderRef:       i.ProviderRef,
		RunnerID:          i.RunnerId,
		CacheDiskID:       i.CacheDiskId,
		CacheDiskName:     i.CacheDiskName,
		State:             i.State,
		Spot:              i.Spot,
		HourlyCostUSD:     i.HourlyCostUsd,
		TriggerReason:     i.TriggerReason,
		TerminationReason: i.TerminationReason,
		JobsExecuted:      i.JobsExecuted,
		CreatedAt:         i.CreatedAt,
		BootedAt:          i.BootedAt,
		TerminatedAt:      i.TerminatedAt,
		LastError:         i.LastError,
	}
}

func toCacheDiskJSON(d *apiv1.CloudCacheDisk) cloudCacheDiskJSON {
	if d == nil {
		return cloudCacheDiskJSON{}
	}
	return cloudCacheDiskJSON{
		ID:                   d.Id,
		ProviderID:           d.ProviderId,
		ProviderName:         d.ProviderName,
		ProviderKind:         d.ProviderKind,
		TemplateID:           d.TemplateId,
		TemplateName:         d.TemplateName,
		Name:                 d.Name,
		Zone:                 d.Zone,
		ProviderRef:          d.ProviderRef,
		SizeGB:               d.SizeGb,
		DiskType:             d.DiskType,
		State:                d.State,
		AttachedInstanceID:   d.AttachedInstanceId,
		AttachedInstanceName: d.AttachedInstanceName,
		BootFailures:         d.BootFailures,
		CooldownUntil:        d.CooldownUntil,
		LastUsedAt:           d.LastUsedAt,
		CreatedAt:            d.CreatedAt,
		DeletedAt:            d.DeletedAt,
		LastError:            d.LastError,
	}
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
		f, oerr := os.Open(path) //nolint:gosec // G703：凭据文件路径来自本机管理员命令行 --credentials-file 参数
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
				Candidates: []string{"status", "enable", "disable", "policy", "replay", "provider", "oidc", "gcp", "template", "instance", "disk", "usage"},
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
	case "policy":
		return a.cloudPolicyCmd(ctx, rest)
	case "replay":
		return a.cloudReplayCmd(ctx, rest)
	case "provider":
		return a.cloudProviderCmd(ctx, rest)
	case "oidc":
		return a.cloudOIDCCmd(ctx, rest)
	case "gcp":
		return a.cloudGCPCmd(ctx, rest)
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
			Candidates: []string{"status", "enable", "disable", "policy", "replay", "provider", "oidc", "gcp", "template", "instance", "disk", "usage"},
			NextSteps:  []string{"运行 kiln cloud --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
}

func policyOrDefault(p string) string {
	if strings.TrimSpace(p) == "" {
		return "balanced"
	}
	return p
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
	policy := policyOrDefault(m.Policy)
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":              true,
			"configured":      m.Configured,
			"global_enabled":  m.GlobalEnabled,
			"policy":          policy,
			"supported_kinds": nonNilSlice(m.SupportedKinds),
			"current_month":   toMonthSummaryJSON(m.CurrentMonth),
		})
	}
	fmt.Fprintf(a.stdout, "配置就绪：%s\n", boolText(m.Configured, "是", "否（需配置 KILN_MASTER_KEY）"))
	fmt.Fprintf(a.stdout, "全局开关：%s\n", boolText(m.GlobalEnabled, "开启", "关闭"))
	fmt.Fprintf(a.stdout, "扩容策略：%s\n", policy)
	fmt.Fprintf(a.stdout, "支持厂商：%s\n", strings.Join(m.SupportedKinds, ", "))
	if cm := m.CurrentMonth; cm != nil {
		fmt.Fprintf(a.stdout, "当月汇总（%s）：活跃实例 %d（启动中 %d），启动 %d，抢占 %d，累计时长 %ds（有效执行 %ds，有效率 %s），估算费用 $%.4f（算力 $%.4f / 授权 $%.4f / 磁盘 $%.4f / IP $%.4f）\n",
			cm.Month, cm.ActiveInstances, cm.BootingInstances, cm.Launches, cm.Preemptions,
			cm.RuntimeSeconds, cm.ExecSeconds, formatExecEfficiency(cm.ExecSeconds, cm.RuntimeSeconds),
			cm.EstimatedCostUsd, cm.ComputeCostUsd, cm.LicenseCostUsd, cm.DiskCostUsd, cm.IpCostUsd)
	}
	return nil
}

type cloudReplayResultJSON struct {
	Policy                string  `json:"policy"`
	FastIdleSeconds       int32   `json:"fast_idle_seconds"`
	JobsTotal             int32   `json:"jobs_total"`
	Launches              int32   `json:"launches"`
	TotalVMSeconds        int64   `json:"total_vm_seconds"`
	ExecSeconds           int64   `json:"exec_seconds"`
	UtilizationPct        float64 `json:"utilization_pct"`
	EstimatedCostUSD      float64 `json:"estimated_cost_usd"`
	QueueWaitP50Sec       float64 `json:"queue_wait_p50_sec"`
	QueueWaitP95Sec       float64 `json:"queue_wait_p95_sec"`
	CompletionP50Sec      float64 `json:"completion_p50_sec"`
	CompletionP95Sec      float64 `json:"completion_p95_sec"`
	UncoveredJobs         int32   `json:"uncovered_jobs"`
	BatchCompletionP50Sec float64 `json:"batch_completion_p50_sec"`
	BatchCompletionP95Sec float64 `json:"batch_completion_p95_sec"`
	ParallelLaunches      int32   `json:"parallel_launches"`
	SerialReuses          int32   `json:"serial_reuses"`
	IncrementalCostUSD    float64 `json:"incremental_cost_usd"`
	EstimatedSavedSeconds float64 `json:"estimated_saved_seconds"`
	DecisionSummary       string  `json:"decision_summary"`
}

func formatReplayDuration(seconds int64) string {
	if seconds <= 0 {
		return "0s"
	}
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	if seconds < 3600 {
		return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%dh%02dm", seconds/3600, (seconds%3600)/60)
}

func (a *app) cloudPolicyCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	if isHelpArg(sub) {
		fmt.Fprint(a.stdout, cloudPolicyUsage)
		return nil
	}
	if sub == "" {
		cl, err := a.client()
		if err != nil {
			return err
		}
		resp, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
		if err != nil {
			return err
		}
		m := resp.Msg
		policy := policyOrDefault(m.Policy)
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok":             true,
				"policy":         policy,
				"configured":     m.Configured,
				"global_enabled": m.GlobalEnabled,
			})
		}
		fmt.Fprintf(a.stdout, "当前弹性扩容策略：%s\n", policy)
		return nil
	}
	if sub != "set" {
		return &cliError{
			Code:       "usage_error",
			Message:    fmt.Sprintf("未知的 cloud policy 子命令 %q", sub),
			Candidates: []string{"set"},
			NextSteps:  []string{"运行 kiln cloud policy --help 查看用法"},
			ExitCode:   exitUsage,
		}
	}
	fs := newFlags("cloud policy set")
	pos, err := a.parse(fs, rest)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cloud policy set frugal|balanced|fast"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.SetAutoscalePolicy(ctx, req(&apiv1.SetAutoscalePolicyRequest{Policy: pos[0]}))
	if err != nil {
		return err
	}
	st := resp.Msg.Status
	policy := policyOrDefault("")
	if st != nil {
		policy = policyOrDefault(st.Policy)
	}
	if a.jsonOutput {
		out := map[string]any{
			"ok":     true,
			"policy": policy,
		}
		if st != nil {
			out["configured"] = st.Configured
			out["global_enabled"] = st.GlobalEnabled
			out["supported_kinds"] = nonNilSlice(st.SupportedKinds)
			out["current_month"] = toMonthSummaryJSON(st.CurrentMonth)
		}
		return a.writeJSON(out)
	}
	fmt.Fprintf(a.stdout, "已将弹性扩容策略切换为 %s\n", policy)
	return nil
}

func (a *app) cloudReplayCmd(ctx context.Context, args []string) error {
	fs := newFlags("cloud replay")
	days := fs.Int("days", 14, "回放历史窗口天数（1-90）")
	var policiesFlag, idleFlag multi
	fs.Var(&policiesFlag, "policies", "待对比的策略档位（逗号分隔，默认 frugal,balanced,fast）")
	fs.Var(&idleFlag, "idle", "待对比的快速空闲回收秒数（逗号分隔，默认 30,60,180）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "cloud replay [--days 14] [--policies frugal,balanced,fast] [--idle 30,60,180]"); err != nil {
		return err
	}
	if *days < 1 || *days > 90 {
		return usageErrorf("无效的 --days %d：必须在 1 到 90 之间", *days)
	}
	policies := splitCommaMulti(policiesFlag)
	rawIdles := splitCommaMulti(idleFlag)
	idles := make([]int32, 0, len(rawIdles))
	for _, raw := range rawIdles {
		v, perr := strconv.ParseInt(raw, 10, 32)
		if perr != nil || v < 0 {
			return usageErrorf("无效的 --idle 秒数 %q：需要非负整数", raw)
		}
		idles = append(idles, int32(v))
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{
		Days:            int32(*days),
		Policies:        policies,
		FastIdleSeconds: idles,
	}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		rows := make([]cloudReplayResultJSON, 0, len(m.Results))
		for _, r := range m.Results {
			rows = append(rows, cloudReplayResultJSON{
				Policy:                r.Policy,
				FastIdleSeconds:       r.FastIdleSeconds,
				JobsTotal:             r.JobsTotal,
				Launches:              r.Launches,
				TotalVMSeconds:        r.TotalVmSeconds,
				ExecSeconds:           r.ExecSeconds,
				UtilizationPct:        r.UtilizationPct,
				EstimatedCostUSD:      r.EstimatedCostUsd,
				QueueWaitP50Sec:       r.QueueWaitP50Sec,
				QueueWaitP95Sec:       r.QueueWaitP95Sec,
				CompletionP50Sec:      r.CompletionP50Sec,
				CompletionP95Sec:      r.CompletionP95Sec,
				UncoveredJobs:         r.UncoveredJobs,
				BatchCompletionP50Sec: r.BatchCompletionP50Sec,
				BatchCompletionP95Sec: r.BatchCompletionP95Sec,
				ParallelLaunches:      r.ParallelLaunches,
				SerialReuses:          r.SerialReuses,
				IncrementalCostUSD:    r.IncrementalCostUsd,
				EstimatedSavedSeconds: r.EstimatedSavedSeconds,
				DecisionSummary:       r.DecisionSummary,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":           true,
			"window_start": m.WindowStart,
			"window_end":   m.WindowEnd,
			"jobs_count":   m.JobsCount,
			"runs_count":   m.RunsCount,
			"results":      rows,
		})
	}
	startStr := time.Unix(m.WindowStart, 0).UTC().Format("2006-01-02 15:04Z")
	endStr := time.Unix(m.WindowEnd, 0).UTC().Format("2006-01-02 15:04Z")
	fmt.Fprintf(a.stdout, "回放窗口：%s ~ %s（任务 %d，run %d）\n", startStr, endStr, m.JobsCount, m.RunsCount)
	if len(m.Results) == 0 {
		fmt.Fprintln(a.stdout, "无回放结果")
		return nil
	}
	rows := make([][]string, 0, len(m.Results))
	for _, r := range m.Results {
		rows = append(rows, []string{
			r.Policy,
			fmt.Sprintf("%ds", r.FastIdleSeconds),
			fmt.Sprintf("%d(%d)", r.Launches, r.ParallelLaunches),
			strconv.Itoa(int(r.SerialReuses)),
			strconv.Itoa(int(r.UncoveredJobs)),
			formatReplayDuration(r.TotalVmSeconds),
			fmt.Sprintf("%.1f%%", r.UtilizationPct),
			fmt.Sprintf("$%.4f($%+.4f)", r.EstimatedCostUsd, r.IncrementalCostUsd),
			fmt.Sprintf("%.0fs", r.EstimatedSavedSeconds),
			fmt.Sprintf("%.1fs / %.1fs", r.QueueWaitP50Sec, r.QueueWaitP95Sec),
			fmt.Sprintf("%.1fs / %.1fs", r.CompletionP50Sec, r.CompletionP95Sec),
			fmt.Sprintf("%.1fs / %.1fs", r.BatchCompletionP50Sec, r.BatchCompletionP95Sec),
		})
	}
	a.table("策略\t空闲回收\t启动(并行)\t复用\t未覆盖\t总开机时长\t有效率\t估算成本(增量)\t预计省时\t排队 P50/P95\t完成 P50/P95\t整批 P50/P95", rows)
	for _, r := range m.Results {
		if r.DecisionSummary != "" {
			fmt.Fprintf(a.stdout, "决策摘要 [%s / %ds]：%s\n", r.Policy, r.FastIdleSeconds, r.DecisionSummary)
		}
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
			p.ProjectId,
			p.CredentialsHint,
			ago(p.LastCheckedAt),
			truncate(p.LastError, 48),
		})
	}
	a.table("ID\t名称\t厂商\t状态\t上限\t项目\t凭据提示\t最近检查\t最近错误", rows)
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
	fmt.Fprintf(a.stdout, "ID：%d\n名称：%s\n厂商：%s\n认证模式：%s\n状态：%s\n实例上限：%d\n项目 ID：%s\n网络：%s\n子网：%s\n集群标签：%s\nVM 服务账号：%s\n",
		p.Id, p.Name, p.Kind, p.AuthMode, boolText(p.Enabled, "启用", "停用"), p.MaxInstances,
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
	if set["name"] {
		msg.Name = new(*newName)
	}
	if set["kind"] {
		msg.Kind = new(*kind)
	}
	if set["project-id"] {
		msg.ProjectId = new(*projectID)
	}
	if set["network"] {
		msg.Network = new(*network)
	}
	if set["subnetwork"] {
		msg.Subnetwork = new(*subnetwork)
	}
	if set["cluster-tag"] {
		msg.ClusterTag = new(*clusterTag)
	}
	if set["vm-service-account"] {
		msg.VmServiceAccountEmail = new(*vmSA)
	}
	if set["auth-mode"] {
		msg.AuthMode = new(strings.TrimSpace(*authMode))
	}
	if set["wif-audience"] {
		msg.WifAudience = new(*wifAudience)
	}
	if set["impersonate-sa"] {
		msg.ImpersonateServiceAccount = new(*impersonateSA)
	}
	if set["wif-subject"] {
		msg.WifSubject = new(*wifSubject)
	}
	if set["max-instances"] {
		msg.MaxInstances = new(*maxInst)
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
