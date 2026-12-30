package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	autoscalingURL = "/settings/autoscaling"
	bytesPerGiB    = 1 << 30
)

type autoscalingPage struct {
	settingsBase
	Configured     bool
	GlobalEnabled  bool
	Policy         string
	SupportedKinds []string
	Providers      []cloudProviderView
	Templates      []cloudTemplateView
	Instances      []cloudInstanceView
	CacheDisks     []cloudCacheDiskView
	MonthlyUsage   []cloudUsageView
	CurrentMonth   cloudMonthSummary
	Form           *formState
}

type cloudProviderView struct {
	ID              int64
	Name            string
	Kind            string
	AuthMode        string
	Enabled         bool
	MaxInstances    int
	ProjectID       string
	Network         string
	Subnetwork      string
	ClusterTag      string
	CredentialsHint string
	HasCredentials  bool
	LastError       string
	LastCheckedAt   *time.Time
}

type cloudTemplateView struct {
	ID                        int64
	ProviderID                int64
	ProviderName              string
	ProviderKind              string
	Name                      string
	Pool                      string
	ScaleMode                 string
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryGiB                 float64
	SchedulableMemoryGiB      float64
	MaxJobs                   int
	NominalCapacity           bool
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	Priority                  int
	MaxInstances              int
	QueueGraceSeconds         int
	IdleTimeoutSeconds        int
	FirstIdleTimeoutSeconds   int
	FastIdleTimeoutSeconds    int
	MaxLifetimeSeconds        int
	MachineType               string
	Image                     string
	DiskSizeGB                int
	DiskType                  string
	CacheDiskEnabled          bool
	CacheDiskSizeGB           int
	CacheDiskType             string
	Zones                     []string
	ExternalIP                bool
	NetworkTier               string
	RunnerDownloadURL         string
	CooldownUntil             *time.Time
	LastError                 string
}

type cloudInstanceView struct {
	ID                int64
	Name              string
	ProviderName      string
	ProviderKind      string
	TemplateName      string
	Zone              string
	CacheDiskName     string
	State             string
	Spot              bool
	TriggerReason     string
	TerminationReason string
	JobsExecuted      int
	CreatedAt         time.Time
	BootedAt          *time.Time
	LastError         string
}

type cloudCacheDiskView struct {
	ID                   int64
	Name                 string
	ProviderName         string
	ProviderKind         string
	TemplateName         string
	Zone                 string
	SizeGB               int
	DiskType             string
	State                string
	AttachedInstanceName string
	BootFailures         int
	CooldownUntil        *time.Time
	LastUsedAt           time.Time
	CreatedAt            time.Time
	DeletedAt            *time.Time
	LastError            string
}

type cloudUsageView struct {
	Month            string
	ProviderKind     string
	ProviderName     string
	TemplateName     string
	Spot             bool
	Launches         int
	Failures         int
	Preemptions      int
	JobsExecuted     int
	RuntimeSeconds   int64
	ExecSeconds      int64
	ComputeCostUSD   float64
	LicenseCostUSD   float64
	DiskCostUSD      float64
	IPCostUSD        float64
	EstimatedCostUSD float64
}

type cloudMonthSummary struct {
	Month            string
	ActiveInstances  int
	BootingInstances int
	Launches         int
	Preemptions      int
	RuntimeSeconds   int64
	ExecSeconds      int64
	ComputeCostUSD   float64
	LicenseCostUSD   float64
	DiskCostUSD      float64
	IPCostUSD        float64
	EstimatedCostUSD float64
}

func (d *Dashboard) loadAutoscaling(ctx context.Context, f *formState) (*autoscalingPage, error) {
	if f == nil {
		f = newForm()
	}
	ov, err := d.admin.AutoscaleOverview(ctx)
	if err != nil {
		return nil, err
	}
	policy := ov.Policy
	if policy == "" {
		policy = string(autoscale.ScalePolicyBalanced)
	}
	return &autoscalingPage{
		Section:        sectionAutoscaling,
		Configured:     d.cfg.MasterKeyConfigured && ov.Configured,
		GlobalEnabled:  ov.GlobalEnabled,
		Policy:         policy,
		SupportedKinds: ov.SupportedKinds,
		Providers:      mapCloudProviderViews(ov.Providers),
		Templates:      mapCloudTemplateViews(ov.Templates),
		Instances:      mapCloudInstanceViews(ov.Instances),
		CacheDisks:     mapCloudCacheDiskViews(ov.CacheDisks),
		MonthlyUsage:   mapCloudUsageViews(ov.MonthlyUsage),
		CurrentMonth:   mapCloudMonthSummary(ov.CurrentMonth),
		Form:           f,
	}, nil
}

func mapCloudMonthSummary(s admin.CloudMonthSummary) cloudMonthSummary {
	return cloudMonthSummary{
		Month:            s.Month,
		ActiveInstances:  s.ActiveInstances,
		BootingInstances: s.BootingInstances,
		Launches:         s.Launches,
		Preemptions:      s.Preemptions,
		RuntimeSeconds:   s.RuntimeSeconds,
		ExecSeconds:      s.ExecSeconds,
		ComputeCostUSD:   s.ComputeCostUSD,
		LicenseCostUSD:   s.LicenseCostUSD,
		DiskCostUSD:      s.DiskCostUSD,
		IPCostUSD:        s.IPCostUSD,
		EstimatedCostUSD: s.EstimatedCostUSD,
	}
}

func mapCloudProviderViews(providers []admin.CloudProviderDetail) []cloudProviderView {
	out := make([]cloudProviderView, 0, len(providers))
	for _, prov := range providers {
		out = append(out, cloudProviderView{
			ID:              prov.ID,
			Name:            prov.Name,
			Kind:            prov.Kind,
			AuthMode:        prov.AuthMode,
			Enabled:         prov.Enabled,
			MaxInstances:    prov.MaxInstances,
			ProjectID:       prov.ProjectID,
			Network:         prov.Network,
			Subnetwork:      prov.Subnetwork,
			ClusterTag:      prov.ClusterTag,
			CredentialsHint: prov.CredentialsHint,
			HasCredentials:  prov.HasCredentials,
			LastError:       prov.LastError,
			LastCheckedAt:   prov.LastCheckedAt,
		})
	}
	return out
}

func mapCloudTemplateViews(templates []admin.CloudTemplateDetail) []cloudTemplateView {
	out := make([]cloudTemplateView, 0, len(templates))
	for _, tpl := range templates {
		schedMemBytes := tpl.MemoryBytes
		if tpl.NominalCapacity && tpl.MaxJobs == 1 {
			schedMemBytes = store.NominalEstimatedMachineMemory(tpl.MemoryBytes)
		}
		out = append(out, cloudTemplateView{
			ID:                        tpl.ID,
			ProviderID:                tpl.ProviderID,
			ProviderName:              tpl.ProviderName,
			ProviderKind:              tpl.ProviderKind,
			Name:                      tpl.Name,
			Pool:                      tpl.Pool,
			ScaleMode:                 string(tpl.ScaleMode),
			Platforms:                 tpl.Platforms,
			Executors:                 tpl.Executors,
			CPU:                       tpl.CPU,
			MemoryGiB:                 float64(tpl.MemoryBytes) / float64(bytesPerGiB),
			SchedulableMemoryGiB:      float64(schedMemBytes) / float64(bytesPerGiB),
			MaxJobs:                   tpl.MaxJobs,
			NominalCapacity:           tpl.NominalCapacity,
			Spot:                      tpl.Spot,
			HourlyCostUSD:             tpl.HourlyCostUSD,
			OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
			DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
			EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
			MinBillingSeconds:         tpl.MinBillingSeconds,
			Priority:                  tpl.Priority,
			MaxInstances:              tpl.MaxInstances,
			QueueGraceSeconds:         tpl.QueueGraceSeconds,
			IdleTimeoutSeconds:        tpl.IdleTimeoutSeconds,
			FirstIdleTimeoutSeconds:   tpl.FirstIdleTimeoutSeconds,
			FastIdleTimeoutSeconds:    tpl.FastIdleTimeoutSeconds,
			MaxLifetimeSeconds:        tpl.MaxLifetimeSeconds,
			MachineType:               tpl.MachineType,
			Image:                     tpl.Image,
			DiskSizeGB:                int(tpl.DiskSizeGB),
			DiskType:                  tpl.DiskType,
			CacheDiskEnabled:          tpl.CacheDiskEnabled,
			CacheDiskSizeGB:           tpl.CacheDiskSizeGB,
			CacheDiskType:             tpl.CacheDiskType,
			Zones:                     tpl.Zones,
			ExternalIP:                tpl.ExternalIP,
			NetworkTier:               tpl.NetworkTier,
			RunnerDownloadURL:         tpl.RunnerDownloadURL,
			CooldownUntil:             tpl.CooldownUntil,
			LastError:                 tpl.LastError,
		})
	}
	return out
}

func mapCloudInstanceViews(instances []admin.CloudInstanceDetail) []cloudInstanceView {
	out := make([]cloudInstanceView, 0, len(instances))
	for _, inst := range instances {
		out = append(out, cloudInstanceView{
			ID:                inst.ID,
			Name:              inst.Name,
			ProviderName:      inst.ProviderName,
			ProviderKind:      inst.ProviderKind,
			TemplateName:      inst.TemplateName,
			Zone:              inst.Zone,
			CacheDiskName:     inst.CacheDiskName,
			State:             string(inst.State),
			Spot:              inst.Spot,
			TriggerReason:     inst.TriggerReason,
			TerminationReason: inst.TerminationReason,
			JobsExecuted:      inst.JobsExecuted,
			CreatedAt:         inst.CreatedAt,
			BootedAt:          inst.BootedAt,
			LastError:         inst.LastError,
		})
	}
	return out
}

func mapCloudCacheDiskViews(disks []admin.CloudCacheDiskDetail) []cloudCacheDiskView {
	out := make([]cloudCacheDiskView, 0, len(disks))
	for _, disk := range disks {
		out = append(out, cloudCacheDiskView{
			ID:                   disk.ID,
			Name:                 disk.Name,
			ProviderName:         disk.ProviderName,
			ProviderKind:         disk.ProviderKind,
			TemplateName:         disk.TemplateName,
			Zone:                 disk.Zone,
			SizeGB:               disk.SizeGB,
			DiskType:             disk.DiskType,
			State:                string(disk.State),
			AttachedInstanceName: disk.AttachedInstanceName,
			BootFailures:         disk.BootFailures,
			CooldownUntil:        disk.CooldownUntil,
			LastUsedAt:           disk.LastUsedAt,
			CreatedAt:            disk.CreatedAt,
			DeletedAt:            disk.DeletedAt,
			LastError:            disk.LastError,
		})
	}
	return out
}

func mapCloudUsageViews(usages []autoscale.MonthlyUsage) []cloudUsageView {
	out := make([]cloudUsageView, 0, len(usages))
	for _, u := range usages {
		out = append(out, cloudUsageView{
			Month:            u.Month,
			ProviderKind:     u.ProviderKind,
			ProviderName:     u.ProviderName,
			TemplateName:     u.TemplateName,
			Spot:             u.Spot,
			Launches:         u.Launches,
			Failures:         u.Failures,
			Preemptions:      u.Preemptions,
			JobsExecuted:     u.JobsExecuted,
			RuntimeSeconds:   u.RuntimeSeconds,
			ExecSeconds:      u.ExecSeconds,
			ComputeCostUSD:   u.ComputeCostUSD,
			LicenseCostUSD:   u.LicenseCostUSD,
			DiskCostUSD:      u.DiskCostUSD,
			IPCostUSD:        u.IPCostUSD,
			EstimatedCostUSD: u.EstimatedCostUSD,
		})
	}
	return out
}

func (d *Dashboard) renderAutoscaling(w http.ResponseWriter, r *http.Request, f *formState, status int) {
	p, err := d.loadAutoscaling(r.Context(), f)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	d.renderPage(w, r, "settings_autoscaling", message(msgSetTitleAutoscaling), p, status)
}

func (d *Dashboard) pageAutoscaling(w http.ResponseWriter, r *http.Request, _ *session) {
	d.renderAutoscaling(w, r, nil, http.StatusOK)
}

func (d *Dashboard) postAutoscalingGlobal(w http.ResponseWriter, r *http.Request, se *session) {
	enabled, ok := parseStrictBool(lastFormValue(r, "enabled"))
	if !ok {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrInvalidBool))
		return
	}
	if _, err := d.admin.SetAutoscaleGlobalEnabled(r.Context(), enabled, se.Login); err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if enabled {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingGlobalEnabled))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingGlobalDisabled))
}

func (d *Dashboard) postAutoscalingPolicy(w http.ResponseWriter, r *http.Request, se *session) {
	raw := strings.TrimSpace(lastFormValue(r, "policy"))
	st, err := d.admin.SetAutoscalePolicy(r.Context(), raw, se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingPolicyUpdated, strArg(argPolicy, st.Policy)))
}
