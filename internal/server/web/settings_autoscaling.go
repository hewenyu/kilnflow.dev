package web

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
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
	p := &autoscalingPage{
		Section:        sectionAutoscaling,
		Configured:     d.cfg.MasterKeyConfigured && ov.Configured,
		GlobalEnabled:  ov.GlobalEnabled,
		Policy:         policy,
		SupportedKinds: ov.SupportedKinds,
		Providers:      make([]cloudProviderView, 0, len(ov.Providers)),
		Templates:      make([]cloudTemplateView, 0, len(ov.Templates)),
		Instances:      make([]cloudInstanceView, 0, len(ov.Instances)),
		CacheDisks:     make([]cloudCacheDiskView, 0, len(ov.CacheDisks)),
		MonthlyUsage:   make([]cloudUsageView, 0, len(ov.MonthlyUsage)),
		CurrentMonth: cloudMonthSummary{
			Month:            ov.CurrentMonth.Month,
			ActiveInstances:  ov.CurrentMonth.ActiveInstances,
			BootingInstances: ov.CurrentMonth.BootingInstances,
			Launches:         ov.CurrentMonth.Launches,
			Preemptions:      ov.CurrentMonth.Preemptions,
			RuntimeSeconds:   ov.CurrentMonth.RuntimeSeconds,
			ExecSeconds:      ov.CurrentMonth.ExecSeconds,
			ComputeCostUSD:   ov.CurrentMonth.ComputeCostUSD,
			LicenseCostUSD:   ov.CurrentMonth.LicenseCostUSD,
			DiskCostUSD:      ov.CurrentMonth.DiskCostUSD,
			IPCostUSD:        ov.CurrentMonth.IPCostUSD,
			EstimatedCostUSD: ov.CurrentMonth.EstimatedCostUSD,
		},
		Form: f,
	}
	for _, prov := range ov.Providers {
		p.Providers = append(p.Providers, cloudProviderView{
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
	for _, tpl := range ov.Templates {
		schedMemBytes := tpl.MemoryBytes
		if tpl.NominalCapacity && tpl.MaxJobs == 1 {
			schedMemBytes = store.NominalEstimatedMachineMemory(tpl.MemoryBytes)
		}
		p.Templates = append(p.Templates, cloudTemplateView{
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
	for _, inst := range ov.Instances {
		p.Instances = append(p.Instances, cloudInstanceView{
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
	for _, disk := range ov.CacheDisks {
		p.CacheDisks = append(p.CacheDisks, cloudCacheDiskView{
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
	for _, u := range ov.MonthlyUsage {
		p.MonthlyUsage = append(p.MonthlyUsage, cloudUsageView{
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
	return p, nil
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

type providerFormData struct {
	id         int64
	name       string
	kind       string
	enabled    bool
	maxInst    int
	projectID  string
	network    string
	subnetwork string
	clusterTag string
	creds      []byte
}

func readProviderForm(r *http.Request) (*formState, providerFormData) {
	f := newForm()
	f.Values["form_kind"] = "provider"
	var data providerFormData
	for _, k := range []string{"id", "name", "kind", "enabled", "max_instances", "project_id", "network", "subnetwork", "cluster_tag"} {
		f.Values[k] = strings.TrimSpace(lastFormValue(r, k))
	}
	if rawID := f.Values["id"]; rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			f.failText("id", message(msgAutoscalingErrProviderID))
		} else {
			data.id = id
		}
	}
	data.name = f.Values["name"]
	if data.name == "" {
		f.failText("name", message(msgAutoscalingErrProviderName))
	}
	data.kind = f.Values["kind"]
	if data.kind == "" {
		data.kind = string(cloud.KindGCP)
		f.Values["kind"] = data.kind
	}
	data.enabled = parseBoolDefault(f.Values["enabled"], true)
	data.maxInst = parseIntField(f, "max_instances", admin.DefaultProviderMaxInstances, 0)
	data.projectID = f.Values["project_id"]
	data.network = f.Values["network"]
	data.subnetwork = f.Values["subnetwork"]
	data.clusterTag = f.Values["cluster_tag"]
	if rawCreds := strings.TrimSpace(r.PostFormValue("credentials_json")); rawCreds != "" {
		data.creds = []byte(rawCreds)
	}
	return f, data
}

func (d *Dashboard) postAutoscalingProvider(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	f, data := readProviderForm(r)
	if data.id == 0 && len(data.creds) == 0 {
		f.failText("credentials_json", message(msgAutoscalingErrCredsRequired))
	}
	if (data.id == 0 || len(data.creds) > 0) && !d.cfg.MasterKeyConfigured {
		f.failText(formGeneral, message(msgAutoscalingErrMasterKey))
	}
	if f.Failed() {
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	var (
		res *admin.CloudProviderWriteResult
		err error
	)
	if data.id == 0 {
		res, err = d.admin.CreateCloudProvider(ctx, admin.CreateCloudProviderParams{
			Name:         data.name,
			Kind:         data.kind,
			Enabled:      new(data.enabled),
			MaxInstances: new(data.maxInst),
			ProjectID:    data.projectID,
			Network:      data.network,
			Subnetwork:   data.subnetwork,
			ClusterTag:   data.clusterTag,
			Credentials:  data.creds,
		}, se.Login)
	} else {
		res, err = d.admin.UpdateCloudProvider(ctx, data.id, "", admin.UpdateCloudProviderParams{
			Name:         new(data.name),
			Kind:         new(data.kind),
			Enabled:      new(data.enabled),
			MaxInstances: new(data.maxInst),
			ProjectID:    new(data.projectID),
			Network:      new(data.network),
			Subnetwork:   new(data.subnetwork),
			ClusterTag:   new(data.clusterTag),
			Credentials:  data.creds,
		}, se.Login)
	}
	if err != nil {
		if dup, ok := errors.AsType[*admin.CloudDuplicateNameError](err); ok {
			f.failText("name", message(msgAutoscalingErrProviderDup, strArg(argName, dup.Name)))
		} else {
			d.failAutoscalingForm(r, f, formGeneral, err)
		}
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}
	prov := res.Provider

	flashID := msgAutoscalingProviderCreated
	if data.id > 0 {
		flashID = msgAutoscalingProviderUpdated
	}
	d.flashMsg(w, r, autoscalingURL, message(flashID, strArg(argName, prov.Name)))
}

func (d *Dashboard) postAutoscalingProviderToggle(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrProviderID))
		return
	}
	enabled, ok := parseStrictBool(lastFormValue(r, "enabled"))
	if !ok {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrInvalidBool))
		return
	}
	prov, err := d.admin.SetCloudProviderEnabled(r.Context(), id, "", enabled, se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if enabled {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderEnabled, strArg(argName, prov.Name)))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderDisabled, strArg(argName, prov.Name)))
}

func (d *Dashboard) postAutoscalingProviderTest(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrProviderID))
		return
	}
	res, err := d.admin.TestCloudProvider(r.Context(), id, "", se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if !res.Report.OK {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTestFailed,
			strArg(argName, res.Provider.Name), strArg(argReason, flashArgText(res.Report.ErrorMessage))))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTested, strArg(argName, res.Provider.Name)))
}

func (d *Dashboard) postAutoscalingProviderDelete(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrProviderID))
		return
	}
	deleted, err := d.admin.DeleteCloudProvider(r.Context(), id, "", se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderDeleted, strArg(argName, deleted.Name)))
}

type templateFormData struct {
	id                        int64
	providerID                int64
	name                      string
	pool                      string
	scaleMode                 autoscale.ScaleMode
	platforms                 []string
	executors                 []string
	cpu                       float64
	memoryBytes               int64
	maxJobs                   int
	nominalCapacity           bool
	spot                      bool
	hourlyCostUSD             float64
	osLicensePerVCPUHourlyUSD float64
	diskGBMonthlyUSD          float64
	ephemeralIPHourlyUSD      float64
	minBillingSeconds         int
	priority                  int
	maxInstances              int
	queueGraceSeconds         int
	idleTimeoutSeconds        int
	firstIdleTimeoutSeconds   int
	fastIdleTimeoutSeconds    *int
	maxLifetimeSeconds        int
	machineType               string
	image                     string
	diskSizeGB                int64
	diskType                  string
	cacheDiskEnabled          bool
	cacheDiskSizeGB           int
	cacheDiskType             string
	zones                     []string
	externalIP                bool
	networkTier               string
	setNetworkTier            bool
	runnerDownload            string
}

func readTemplateForm(r *http.Request) (*formState, templateFormData) {
	f := newForm()
	f.Values["form_kind"] = "template"
	var data templateFormData
	fields := []string{
		"id", "provider_id", "name", "pool", "scale_mode", "platforms", "executors",
		"cpu", "memory_gib", "max_jobs", "nominal_capacity", "spot", "hourly_cost_usd",
		"os_license_per_vcpu_hourly_usd", "disk_gb_monthly_usd", "ephemeral_ip_hourly_usd", "min_billing_seconds",
		"priority", "max_instances",
		"queue_grace_seconds", "idle_timeout_seconds", "first_idle_timeout_seconds", "fast_idle_timeout_seconds", "max_lifetime_seconds",
		"machine_type", "image", "disk_size_gb", "disk_type",
		"cache_disk_enabled", "cache_disk_size_gb", "cache_disk_type",
		"zones", "external_ip", "network_tier", "runner_download_url",
	}
	for _, k := range fields {
		f.Values[k] = strings.TrimSpace(lastFormValue(r, k))
	}
	if rawID := f.Values["id"]; rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			f.failText("id", message(msgAutoscalingErrTemplateID))
		} else {
			data.id = id
		}
	}
	provID, err := strconv.ParseInt(f.Values["provider_id"], 10, 64)
	if err != nil || provID <= 0 {
		f.failText("provider_id", message(msgAutoscalingErrProviderRequired))
	}
	name := f.Values["name"]
	if name == "" {
		f.failText("name", message(msgAutoscalingErrTemplateName))
	}
	pool := f.Values["pool"]
	if pool == "" {
		pool = store.DefaultPool
		f.Values["pool"] = pool
	}
	mode := autoscale.ScaleMode(f.Values["scale_mode"])
	if mode == "" {
		mode = autoscale.ScaleModeAuto
		f.Values["scale_mode"] = string(mode)
	}
	if !admin.ValidScaleMode(mode) {
		f.failText("scale_mode", message(msgAutoscalingErrScaleMode))
	}
	platforms := splitList(f.Values["platforms"])
	if len(platforms) == 0 {
		f.failText("platforms", message(msgAutoscalingErrPlatformsReq))
	}
	executors := splitList(f.Values["executors"])
	if len(executors) == 0 {
		f.failText("executors", message(msgAutoscalingErrExecutorsReq))
	}
	cpu := parsePositiveFloatField(f, "cpu", msgAutoscalingErrCPUPositive)
	memGiB := parsePositiveFloatField(f, "memory_gib", msgAutoscalingErrMemoryPositive)
	hourlyCost := parseNonNegFloatField(f, "hourly_cost_usd", 0)
	osLicenseCost := parseNonNegFloatField(f, "os_license_per_vcpu_hourly_usd", 0)
	diskMonthlyCost := parseNonNegFloatField(f, "disk_gb_monthly_usd", 0)
	ephemeralIPCost := parseNonNegFloatField(f, "ephemeral_ip_hourly_usd", 0)
	minBillingSec := parseIntField(f, "min_billing_seconds", admin.DefaultTemplateMinBillingSec, 0)
	maxJobs := parseIntField(f, "max_jobs", admin.DefaultTemplateMaxJobs, 1)
	priority := parseIntField(f, "priority", admin.DefaultTemplatePriority, math.MinInt32)
	maxInst := parseIntField(f, "max_instances", admin.DefaultTemplateMaxInstances, 0)
	queueGrace := parseIntField(f, "queue_grace_seconds", admin.DefaultTemplateQueueGraceSec, 0)
	idleSec := parseIntField(f, "idle_timeout_seconds", admin.DefaultTemplateIdleTimeoutSec, admin.MinIdleTimeoutSec)
	firstIdleSec := parseIntField(f, "first_idle_timeout_seconds", admin.DefaultTemplateFirstIdleSec, admin.MinIdleTimeoutSec)
	fastIdleSec := parseFastIdleField(f, idleSec)
	maxLifeSec := parseIntField(f, "max_lifetime_seconds", admin.DefaultTemplateMaxLifetimeSec, admin.MinMaxLifetimeSec)
	diskSizeGB := parseIntField(f, "disk_size_gb", admin.DefaultTemplateDiskSizeGB, 0)
	diskType := f.Values["disk_type"]
	if diskType == "" {
		diskType = admin.DefaultTemplateDiskType
	}
	cacheDiskEnabled := parseBoolDefault(f.Values["cache_disk_enabled"], false)
	cacheDiskSizeGB := parseCacheDiskSizeField(f, cacheDiskEnabled)
	networkTier, setNetworkTier := parseNetworkTierField(f)

	data.providerID = provID
	data.name = name
	data.pool = pool
	data.scaleMode = mode
	data.platforms = platforms
	data.executors = executors
	data.cpu = cpu
	data.memoryBytes = int64(math.Round(memGiB * float64(bytesPerGiB)))
	data.maxJobs = maxJobs
	data.nominalCapacity = parseBoolDefault(f.Values["nominal_capacity"], false)
	if data.nominalCapacity && data.maxJobs != 1 {
		f.failText("nominal_capacity", message(msgAutoscalingErrNominalExclusive))
	}
	data.spot = parseBoolDefault(f.Values["spot"], true)
	data.hourlyCostUSD = hourlyCost
	data.osLicensePerVCPUHourlyUSD = osLicenseCost
	data.diskGBMonthlyUSD = diskMonthlyCost
	data.ephemeralIPHourlyUSD = ephemeralIPCost
	data.minBillingSeconds = minBillingSec
	data.priority = priority
	data.maxInstances = maxInst
	data.queueGraceSeconds = queueGrace
	data.idleTimeoutSeconds = idleSec
	data.firstIdleTimeoutSeconds = firstIdleSec
	data.fastIdleTimeoutSeconds = fastIdleSec
	data.maxLifetimeSeconds = maxLifeSec
	data.machineType = f.Values["machine_type"]
	data.image = f.Values["image"]
	data.diskSizeGB = int64(diskSizeGB)
	data.diskType = diskType
	data.cacheDiskEnabled = cacheDiskEnabled
	data.cacheDiskSizeGB = cacheDiskSizeGB
	data.cacheDiskType = f.Values["cache_disk_type"]
	data.zones = splitList(f.Values["zones"])
	data.externalIP = parseBoolDefault(f.Values["external_ip"], true)
	data.networkTier = networkTier
	data.setNetworkTier = setNetworkTier
	data.runnerDownload = f.Values["runner_download_url"]
	return f, data
}

func (d *Dashboard) postAutoscalingTemplate(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	f, data := readTemplateForm(r)
	if f.Failed() {
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	var (
		tpl *admin.CloudTemplateDetail
		err error
	)
	if data.id == 0 {
		tpl, err = d.admin.CreateCloudTemplate(ctx, admin.CreateCloudTemplateParams{
			ProviderID:                data.providerID,
			Name:                      data.name,
			Pool:                      data.pool,
			ScaleMode:                 data.scaleMode,
			Platforms:                 data.platforms,
			Executors:                 data.executors,
			CPU:                       data.cpu,
			MemoryBytes:               data.memoryBytes,
			MaxJobs:                   new(data.maxJobs),
			NominalCapacity:           data.nominalCapacity,
			Spot:                      new(data.spot),
			HourlyCostUSD:             data.hourlyCostUSD,
			OSLicensePerVCPUHourlyUSD: data.osLicensePerVCPUHourlyUSD,
			DiskGBMonthlyUSD:          data.diskGBMonthlyUSD,
			EphemeralIPHourlyUSD:      data.ephemeralIPHourlyUSD,
			MinBillingSeconds:         new(data.minBillingSeconds),
			Priority:                  new(data.priority),
			MaxInstances:              new(data.maxInstances),
			QueueGraceSeconds:         new(data.queueGraceSeconds),
			IdleTimeoutSeconds:        new(data.idleTimeoutSeconds),
			FirstIdleTimeoutSeconds:   new(data.firstIdleTimeoutSeconds),
			FastIdleTimeoutSeconds:    data.fastIdleTimeoutSeconds,
			MaxLifetimeSeconds:        new(data.maxLifetimeSeconds),
			MachineType:               data.machineType,
			Image:                     data.image,
			DiskSizeGB:                new(data.diskSizeGB),
			DiskType:                  data.diskType,
			CacheDiskEnabled:          data.cacheDiskEnabled,
			CacheDiskSizeGB:           new(data.cacheDiskSizeGB),
			CacheDiskType:             data.cacheDiskType,
			Zones:                     data.zones,
			ExternalIP:                new(data.externalIP),
			NetworkTier:               data.networkTier,
			RunnerDownloadURL:         data.runnerDownload,
		}, se.Login)
	} else {
		var networkTier *string
		if data.setNetworkTier {
			networkTier = new(data.networkTier)
		}
		tpl, err = d.admin.UpdateCloudTemplate(ctx, data.id, "", admin.UpdateCloudTemplateParams{
			ProviderID:                new(data.providerID),
			Name:                      new(data.name),
			Pool:                      new(data.pool),
			ScaleMode:                 new(data.scaleMode),
			Platforms:                 data.platforms,
			SetPlatforms:              true,
			Executors:                 data.executors,
			SetExecutors:              true,
			CPU:                       new(data.cpu),
			MemoryBytes:               new(data.memoryBytes),
			MaxJobs:                   new(data.maxJobs),
			NominalCapacity:           new(data.nominalCapacity),
			Spot:                      new(data.spot),
			HourlyCostUSD:             new(data.hourlyCostUSD),
			OSLicensePerVCPUHourlyUSD: new(data.osLicensePerVCPUHourlyUSD),
			DiskGBMonthlyUSD:          new(data.diskGBMonthlyUSD),
			EphemeralIPHourlyUSD:      new(data.ephemeralIPHourlyUSD),
			MinBillingSeconds:         new(data.minBillingSeconds),
			Priority:                  new(data.priority),
			MaxInstances:              new(data.maxInstances),
			QueueGraceSeconds:         new(data.queueGraceSeconds),
			IdleTimeoutSeconds:        new(data.idleTimeoutSeconds),
			FirstIdleTimeoutSeconds:   new(data.firstIdleTimeoutSeconds),
			FastIdleTimeoutSeconds:    data.fastIdleTimeoutSeconds,
			MaxLifetimeSeconds:        new(data.maxLifetimeSeconds),
			MachineType:               new(data.machineType),
			Image:                     new(data.image),
			DiskSizeGB:                new(data.diskSizeGB),
			DiskType:                  new(data.diskType),
			CacheDiskEnabled:          new(data.cacheDiskEnabled),
			CacheDiskSizeGB:           new(data.cacheDiskSizeGB),
			CacheDiskType:             new(data.cacheDiskType),
			Zones:                     data.zones,
			SetZones:                  true,
			ExternalIP:                new(data.externalIP),
			NetworkTier:               networkTier,
			RunnerDownloadURL:         new(data.runnerDownload),
		}, se.Login)
	}
	if err != nil {
		if dup, ok := errors.AsType[*admin.CloudDuplicateNameError](err); ok {
			f.failText("name", message(msgAutoscalingErrTemplateDup, strArg(argName, dup.Name)))
		} else {
			d.failAutoscalingForm(r, f, formGeneral, err)
		}
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	flashID := msgAutoscalingTemplateCreated
	if data.id > 0 {
		flashID = msgAutoscalingTemplateUpdated
	}
	d.flashMsg(w, r, autoscalingURL, message(flashID, strArg(argName, tpl.Name)))
}

func (d *Dashboard) postAutoscalingTemplateMode(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrTemplateID))
		return
	}
	mode := autoscale.ScaleMode(strings.TrimSpace(lastFormValue(r, "scale_mode")))
	tpl, err := d.admin.SetCloudTemplateScaleMode(r.Context(), id, "", mode, se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingTemplateMode, strArg(argName, tpl.Name), strArg(argMode, string(mode))))
}

func (d *Dashboard) postAutoscalingTemplateDelete(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrTemplateID))
		return
	}
	deleted, err := d.admin.DeleteCloudTemplate(r.Context(), id, "", se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingTemplateDeleted, strArg(argName, deleted.Name)))
}

func (d *Dashboard) postAutoscalingInstanceTerminate(w http.ResponseWriter, r *http.Request, se *session) {
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrInstanceID))
		return
	}
	inst, err := d.admin.TerminateCloudInstance(r.Context(), id, "", se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingInstanceDraining, strArg(argName, inst.Name)))
}

func (d *Dashboard) postAutoscalingCacheDiskDelete(w http.ResponseWriter, r *http.Request, se *session) {
	name := strings.TrimSpace(lastFormValue(r, "name"))
	if name == "" {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrCacheDiskName))
		return
	}
	disk, err := d.admin.DeleteCloudCacheDisk(r.Context(), name, se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingCacheDiskDeleting, strArg(argName, disk.Name)))
}

func (d *Dashboard) failAutoscalingForm(r *http.Request, f *formState, field string, err error) {
	f.failText(field, d.failureText(r, err))
}

func lastFormValue(r *http.Request, key string) string {
	vals := r.PostForm[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

func parseStrictBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

func parseBoolDefault(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "on":
		return true
	case "false", "0", "off":
		return false
	default:
		return def
	}
}

func parseIntField(f *formState, key string, def, minVal int) int {
	raw := f.Values[key]
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal {
		f.failText(key, message(msgAutoscalingErrIntMin, strArg(argName, key), intArg(argMin, int64(minVal))))
		return def
	}
	return v
}

func parseCacheDiskSizeField(f *formState, enabled bool) int {
	raw := f.Values["cache_disk_size_gb"]
	if raw == "" {
		if enabled {
			return admin.DefaultTemplateCacheDiskSizeGB
		}
		return 0
	}
	v, err := strconv.Atoi(raw)
	inRange := err == nil && v >= admin.MinTemplateCacheDiskSizeGB && v <= admin.MaxTemplateCacheDiskSizeGB
	if inRange || (!enabled && err == nil && v == 0) {
		return v
	}
	f.failText("cache_disk_size_gb", message(msgAutoscalingErrCacheDiskSize,
		intArg(argMin, admin.MinTemplateCacheDiskSizeGB), intArg(argMax, admin.MaxTemplateCacheDiskSizeGB)))
	return 0
}

func parseFastIdleField(f *formState, idleSec int) *int {
	raw := f.Values["fast_idle_timeout_seconds"]
	if raw == "" {
		return nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || (v != 0 && (v < admin.MinFastIdleTimeoutSec || v > idleSec)) {
		f.failText("fast_idle_timeout_seconds", message(msgAutoscalingErrFastIdle,
			intArg(argMin, admin.MinFastIdleTimeoutSec), intArg(argMax, int64(idleSec))))
		return nil
	}
	return &v
}

func parseNetworkTierField(f *formState) (string, bool) {
	raw := f.Values["network_tier"]
	if raw == "" {
		return "", false
	}
	tier := strings.ToUpper(raw)
	if !admin.ValidNetworkTier(tier) {
		f.failText("network_tier", message(msgAutoscalingErrNetworkTier))
		return "", false
	}
	f.Values["network_tier"] = tier
	return tier, true
}

func parsePositiveFloatField(f *formState, key string, msg msgID) float64 {
	v, err := strconv.ParseFloat(f.Values[key], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		f.failText(key, message(msg))
		return 0
	}
	return v
}

func parseNonNegFloatField(f *formState, key string, def float64) float64 {
	raw := f.Values[key]
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		f.failText(key, message(msgAutoscalingErrNonNeg, strArg(argName, key)))
		return def
	}
	return v
}
