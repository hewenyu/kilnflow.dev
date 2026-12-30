package main

import (
	"fmt"
	"math"
	"strconv"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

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
