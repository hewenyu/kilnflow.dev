package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	autoscalingURL = "/settings/autoscaling"

	bytesPerGiB         = 1 << 30
	providerTestTimeout = 15 * time.Second

	defaultProviderMaxInstances   = 5
	defaultTemplateMaxJobs        = 1
	defaultTemplatePriority       = 100
	defaultTemplateMaxInstances   = 2
	defaultTemplateQueueGraceSec  = 60
	defaultTemplateIdleTimeoutSec = 600
	defaultTemplateFirstIdleSec   = 300
	defaultTemplateMaxLifetimeSec = 21600
	defaultTemplateDiskSizeGB     = 50
	defaultTemplateDiskType       = "pd-balanced"

	minIdleTimeoutSec = 60
	minMaxLifetimeSec = 300

	pgErrUniqueViolation = "23505"
)

type autoscalingPage struct {
	settingsBase
	Configured     bool
	GlobalEnabled  bool
	SupportedKinds []string
	Providers      []cloudProviderView
	Templates      []cloudTemplateView
	Instances      []cloudInstanceView
	MonthlyUsage   []cloudUsageView
	CurrentMonth   cloudMonthSummary
	Form           *formState
}

type cloudProviderView struct {
	ID              int64
	Name            string
	Kind            string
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
	ID                      int64
	ProviderID              int64
	ProviderName            string
	ProviderKind            string
	Name                    string
	Pool                    string
	ScaleMode               string
	Platforms               []string
	Executors               []string
	CPU                     float64
	MemoryGiB               float64
	MaxJobs                 int
	Spot                    bool
	HourlyCostUSD           float64
	Priority                int
	MaxInstances            int
	QueueGraceSeconds       int
	IdleTimeoutSeconds      int
	FirstIdleTimeoutSeconds int
	MaxLifetimeSeconds      int
	MachineType             string
	Image                   string
	DiskSizeGB              int
	DiskType                string
	Zones                   []string
	ExternalIP              bool
	RunnerDownloadURL       string
	CooldownUntil           *time.Time
	LastError               string
}

type cloudInstanceView struct {
	ID                int64
	Name              string
	ProviderName      string
	ProviderKind      string
	TemplateName      string
	Zone              string
	State             string
	Spot              bool
	TriggerReason     string
	TerminationReason string
	JobsExecuted      int
	CreatedAt         time.Time
	BootedAt          *time.Time
	LastError         string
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
	EstimatedCostUSD float64
}

type cloudMonthSummary struct {
	Month            string
	ActiveInstances  int
	BootingInstances int
	Launches         int
	Preemptions      int
	RuntimeSeconds   int64
	EstimatedCostUSD float64
}

func (d *Dashboard) kickHub() {
	if d.hub != nil {
		d.hub.All()
	}
}

func (d *Dashboard) supportedCloudKinds() []string {
	if d.cloud == nil {
		return []string{}
	}
	kinds := d.cloud.Kinds()
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return out
}

func (d *Dashboard) loadAutoscaling(ctx context.Context, f *formState) (*autoscalingPage, error) {
	if f == nil {
		f = newForm()
	}
	month := time.Now().UTC().Format("2006-01")
	p := &autoscalingPage{
		Section:        sectionAutoscaling,
		Configured:     d.cfg.MasterKeyConfigured && d.autoscale != nil,
		SupportedKinds: d.supportedCloudKinds(),
		Providers:      []cloudProviderView{},
		Templates:      []cloudTemplateView{},
		Instances:      []cloudInstanceView{},
		MonthlyUsage:   []cloudUsageView{},
		CurrentMonth:   cloudMonthSummary{Month: month},
		Form:           f,
	}
	if d.autoscale == nil {
		return p, nil
	}

	var err error
	if p.GlobalEnabled, err = d.autoscale.GlobalEnabled(ctx); err != nil {
		return nil, err
	}
	providers, err := d.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	provByID := make(map[int64]autoscale.CloudProvider, len(providers))
	for _, prov := range providers {
		provByID[prov.ID] = prov
		p.Providers = append(p.Providers, newCloudProviderView(prov))
	}

	templates, err := d.autoscale.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	tplByID := make(map[int64]autoscale.CloudTemplate, len(templates))
	for _, tpl := range templates {
		tplByID[tpl.ID] = tpl
		p.Templates = append(p.Templates, newCloudTemplateView(tpl, provByID[tpl.ProviderID]))
	}

	instances, err := d.autoscale.ListActiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	for _, inst := range instances {
		p.CurrentMonth.ActiveInstances++
		if inst.State == autoscale.InstanceCreating || inst.State == autoscale.InstanceBooting {
			p.CurrentMonth.BootingInstances++
		}
		prov := provByID[inst.ProviderID]
		tpl := tplByID[inst.TemplateID]
		p.Instances = append(p.Instances, cloudInstanceView{
			ID:                inst.ID,
			Name:              inst.Name,
			ProviderName:      prov.Name,
			ProviderKind:      prov.Kind,
			TemplateName:      tpl.Name,
			Zone:              inst.Zone,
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

	usage, err := d.autoscale.ListMonthlyUsage(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, u := range usage {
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
			EstimatedCostUSD: u.EstimatedCostUSD,
		})
		if u.Month == month {
			p.CurrentMonth.Launches += u.Launches
			p.CurrentMonth.Preemptions += u.Preemptions
			p.CurrentMonth.RuntimeSeconds += u.RuntimeSeconds
			p.CurrentMonth.EstimatedCostUSD += u.EstimatedCostUSD
		}
	}
	return p, nil
}

func newCloudProviderView(prov autoscale.CloudProvider) cloudProviderView {
	var cfg gcp.ProviderConfig
	if len(prov.Config) > 0 {
		_ = json.Unmarshal(prov.Config, &cfg)
	}
	return cloudProviderView{
		ID:              prov.ID,
		Name:            prov.Name,
		Kind:            prov.Kind,
		Enabled:         prov.Enabled,
		MaxInstances:    prov.MaxInstances,
		ProjectID:       cfg.ProjectID,
		Network:         cfg.Network,
		Subnetwork:      cfg.Subnetwork,
		ClusterTag:      cfg.ClusterTag,
		CredentialsHint: prov.CredentialsHint,
		HasCredentials:  prov.HasCredentials,
		LastError:       prov.LastError,
		LastCheckedAt:   prov.LastCheckedAt,
	}
}

func newCloudTemplateView(tpl autoscale.CloudTemplate, prov autoscale.CloudProvider) cloudTemplateView {
	var cfg gcp.TemplateConfig
	if len(tpl.ProviderConfig) > 0 {
		_ = json.Unmarshal(tpl.ProviderConfig, &cfg)
	}
	platforms := tpl.Platforms
	if platforms == nil {
		platforms = []string{}
	}
	executors := tpl.Executors
	if executors == nil {
		executors = []string{}
	}
	zones := cfg.Zones
	if zones == nil {
		zones = []string{}
	}
	return cloudTemplateView{
		ID:                      tpl.ID,
		ProviderID:              tpl.ProviderID,
		ProviderName:            prov.Name,
		ProviderKind:            prov.Kind,
		Name:                    tpl.Name,
		Pool:                    tpl.Pool,
		ScaleMode:               string(tpl.ScaleMode),
		Platforms:               platforms,
		Executors:               executors,
		CPU:                     tpl.CPU,
		MemoryGiB:               float64(tpl.MemoryBytes) / float64(bytesPerGiB),
		MaxJobs:                 tpl.MaxJobs,
		Spot:                    tpl.Spot,
		HourlyCostUSD:           tpl.HourlyCostUSD,
		Priority:                tpl.Priority,
		MaxInstances:            tpl.MaxInstances,
		QueueGraceSeconds:       tpl.QueueGraceSeconds,
		IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
		MachineType:             cfg.MachineType,
		Image:                   cfg.Image,
		DiskSizeGB:              int(cfg.DiskSizeGB),
		DiskType:                cfg.DiskType,
		Zones:                   zones,
		ExternalIP:              cfg.HasExternalIP(),
		RunnerDownloadURL:       cfg.RunnerDownloadURL,
		CooldownUntil:           tpl.CooldownUntil,
		LastError:               tpl.LastError,
	}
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
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	enabled, ok := parseStrictBool(lastFormValue(r, "enabled"))
	if !ok {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的开关参数")))
		return
	}
	if err := d.autoscale.SetGlobalEnabled(r.Context(), enabled); err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(r.Context(), se.Login, "autoscaling.global", map[string]any{"enabled": enabled})
	d.kickHub()
	if enabled {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingGlobalEnabled))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingGlobalDisabled))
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
			f.failText("id", rawText("无效的云账号 ID"))
		} else {
			data.id = id
		}
	}
	data.name = f.Values["name"]
	if data.name == "" {
		f.failText("name", rawText("请填写云账号名称"))
	}
	data.kind = f.Values["kind"]
	if data.kind == "" {
		data.kind = string(cloud.KindGCP)
		f.Values["kind"] = data.kind
	}
	data.enabled = parseBoolDefault(f.Values["enabled"], true)
	data.maxInst = parseIntField(f, "max_instances", defaultProviderMaxInstances, 0)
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
	if d.autoscale == nil {
		f.failText(formGeneral, rawText("弹性伸缩存储未初始化"))
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}
	drv, ok := d.cloud.Get(cloud.Kind(data.kind))
	if !ok {
		f.failText("kind", rawText("不支持的云厂商类型："+data.kind))
	}
	if data.id == 0 && len(data.creds) == 0 {
		f.failText("credentials_json", rawText("新建云账号时必须填写凭据 JSON"))
	}
	if (data.id == 0 || len(data.creds) > 0) && !d.cfg.MasterKeyConfigured {
		f.failText(formGeneral, rawText("未配置 KILN_MASTER_KEY，无法加密保存云账号凭据"))
	}
	if f.Failed() {
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	var existingCfg gcp.ProviderConfig
	var credsForValidation []byte
	if data.id > 0 {
		existing, err := d.autoscale.GetProvider(ctx, data.id)
		if err != nil {
			d.failAutoscalingForm(r, f, formGeneral, err)
			d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
			return
		}
		if len(existing.Config) > 0 {
			_ = json.Unmarshal(existing.Config, &existingCfg)
		}
		if len(data.creds) > 0 {
			credsForValidation = data.creds
		} else {
			decrypted, err := d.autoscale.DecryptProviderCredentials(ctx, data.id)
			if err != nil {
				d.failAutoscalingForm(r, f, formGeneral, err)
				d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
				return
			}
			credsForValidation = decrypted
		}
	} else {
		credsForValidation = data.creds
	}

	existingCfg.ProjectID = data.projectID
	existingCfg.Network = data.network
	existingCfg.Subnetwork = data.subnetwork
	existingCfg.ClusterTag = data.clusterTag
	cfgJSON, err := json.Marshal(existingCfg)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	hint, err := drv.ValidateProviderConfig(cfgJSON, credsForValidation)
	if err != nil {
		f.failText(formGeneral, rawText(err.Error()))
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	in := autoscale.ProviderInput{
		Name:         data.name,
		Kind:         data.kind,
		Enabled:      data.enabled,
		MaxInstances: data.maxInst,
		Config:       cfgJSON,
	}
	if len(data.creds) > 0 {
		in.Credentials = data.creds
		in.CredentialsHint = hint
	}

	var prov *autoscale.CloudProvider
	if data.id == 0 {
		prov, err = d.autoscale.CreateProvider(ctx, in)
	} else {
		prov, err = d.autoscale.UpdateProvider(ctx, data.id, in)
	}
	if err != nil {
		if isPGUniqueViolation(err) {
			f.failText("name", rawText(fmt.Sprintf("云账号名称 %s 已存在", data.name)))
		} else {
			d.failAutoscalingForm(r, f, formGeneral, err)
		}
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	action := "autoscaling.provider.create"
	flashID := msgAutoscalingProviderCreated
	if data.id > 0 {
		action = "autoscaling.provider.update"
		flashID = msgAutoscalingProviderUpdated
	}
	d.auditBestEffort(ctx, se.Login, action, map[string]any{
		"id": prov.ID, "name": prov.Name, "kind": prov.Kind, "enabled": prov.Enabled,
		"max_instances": prov.MaxInstances, "rotated_credentials": data.id > 0 && len(data.creds) > 0,
	})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(flashID, strArg(argName, prov.Name)))
}

func (d *Dashboard) postAutoscalingProviderToggle(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的云账号 ID")))
		return
	}
	enabled, ok := parseStrictBool(lastFormValue(r, "enabled"))
	if !ok {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的开关参数")))
		return
	}
	prov, err := d.autoscale.GetProvider(ctx, id)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if err := d.autoscale.SetProviderEnabled(ctx, id, enabled); err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.provider.toggle", map[string]any{"id": id, "name": prov.Name, "enabled": enabled})
	d.kickHub()
	if enabled {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderEnabled, strArg(argName, prov.Name)))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderDisabled, strArg(argName, prov.Name)))
}

func (d *Dashboard) postAutoscalingProviderTest(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的云账号 ID")))
		return
	}
	prov, err := d.autoscale.GetProvider(ctx, id)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	drv, ok := d.cloud.Get(cloud.Kind(prov.Kind))
	if !ok {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTestFailed, strArg(argName, prov.Name), strArg(argReason, "不支持的云厂商类型："+prov.Kind)))
		return
	}
	creds, err := d.autoscale.DecryptProviderCredentials(ctx, id)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	client, err := drv.Open(prov.Config, creds)
	if err != nil {
		_ = d.autoscale.UpdateProviderHealth(ctx, id, time.Now().UTC(), err.Error())
		d.auditBestEffort(ctx, se.Login, "autoscaling.provider.test", map[string]any{"id": id, "name": prov.Name, "ok": false})
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTestFailed, strArg(argName, prov.Name), strArg(argReason, err.Error())))
		return
	}
	testCtx, cancel := context.WithTimeout(ctx, providerTestTimeout)
	defer cancel()
	testErr := client.TestConnection(testCtx)
	lastErr := ""
	if testErr != nil {
		lastErr = testErr.Error()
	}
	if err := d.autoscale.UpdateProviderHealth(ctx, id, time.Now().UTC(), lastErr); err != nil {
		d.log.Warn("记录云账号连通性检查结果失败", "provider_id", id, "err", err)
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.provider.test", map[string]any{"id": id, "name": prov.Name, "ok": testErr == nil})
	if testErr != nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTestFailed, strArg(argName, prov.Name), strArg(argReason, testErr.Error())))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderTested, strArg(argName, prov.Name)))
}

func (d *Dashboard) postAutoscalingProviderDelete(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的云账号 ID")))
		return
	}
	var name string
	err := d.db.Tx(ctx, func(tx pgx.Tx) error {
		if qerr := tx.QueryRow(ctx, `SELECT name FROM cloud_providers WHERE id=$1 FOR UPDATE`, id).Scan(&name); errors.Is(qerr, pgx.ErrNoRows) {
			return autoscale.ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		var active int
		if qerr := tx.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
			WHERE provider_id=$1 AND state IN ('creating','booting','online','draining','deleting')`, id).Scan(&active); qerr != nil {
			return qerr
		}
		if active > 0 {
			return fmt.Errorf("云账号 %s 仍有 %d 台活跃弹性实例，请先停用并等待或手动终止后再删除", name, active)
		}
		_, qerr := tx.Exec(ctx, `DELETE FROM cloud_providers WHERE id=$1`, id)
		return qerr
	})
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.provider.delete", map[string]any{"id": id, "name": name})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingProviderDeleted, strArg(argName, name)))
}

type templateFormData struct {
	id             int64
	input          autoscale.TemplateInput
	machineType    string
	image          string
	diskSizeGB     int64
	diskType       string
	zones          []string
	externalIP     bool
	runnerDownload string
}

func readTemplateForm(r *http.Request) (*formState, templateFormData) {
	f := newForm()
	f.Values["form_kind"] = "template"
	var data templateFormData
	fields := []string{
		"id", "provider_id", "name", "pool", "scale_mode", "platforms", "executors",
		"cpu", "memory_gib", "max_jobs", "spot", "hourly_cost_usd", "priority", "max_instances",
		"queue_grace_seconds", "idle_timeout_seconds", "first_idle_timeout_seconds", "max_lifetime_seconds",
		"machine_type", "image", "disk_size_gb", "disk_type", "zones", "external_ip", "runner_download_url",
	}
	for _, k := range fields {
		f.Values[k] = strings.TrimSpace(lastFormValue(r, k))
	}
	if rawID := f.Values["id"]; rawID != "" {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			f.failText("id", rawText("无效的模板 ID"))
		} else {
			data.id = id
		}
	}
	provID, err := strconv.ParseInt(f.Values["provider_id"], 10, 64)
	if err != nil || provID <= 0 {
		f.failText("provider_id", rawText("请选择云账号"))
	}
	name := f.Values["name"]
	if name == "" {
		f.failText("name", rawText("请填写模板名称"))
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
	if !validScaleMode(mode) {
		f.failText("scale_mode", rawText("扩容模式必须是 off、missing_only 或 auto"))
	}
	platforms := splitList(f.Values["platforms"])
	if len(platforms) == 0 {
		f.failText("platforms", rawText("请至少填写一个目标平台"))
	}
	executors := splitList(f.Values["executors"])
	if len(executors) == 0 {
		f.failText("executors", rawText("请至少填写一个执行器"))
	}
	cpu := parsePositiveFloatField(f, "cpu", "CPU 核数必须大于 0")
	memGiB := parsePositiveFloatField(f, "memory_gib", "内存（GiB）必须大于 0")
	hourlyCost := parseNonNegFloatField(f, "hourly_cost_usd", 0)
	maxJobs := parseIntField(f, "max_jobs", defaultTemplateMaxJobs, 1)
	priority := parseIntField(f, "priority", defaultTemplatePriority, math.MinInt32)
	maxInst := parseIntField(f, "max_instances", defaultTemplateMaxInstances, 0)
	queueGrace := parseIntField(f, "queue_grace_seconds", defaultTemplateQueueGraceSec, 0)
	idleSec := parseIntField(f, "idle_timeout_seconds", defaultTemplateIdleTimeoutSec, minIdleTimeoutSec)
	firstIdleSec := parseIntField(f, "first_idle_timeout_seconds", defaultTemplateFirstIdleSec, minIdleTimeoutSec)
	maxLifeSec := parseIntField(f, "max_lifetime_seconds", defaultTemplateMaxLifetimeSec, minMaxLifetimeSec)
	diskSizeGB := parseIntField(f, "disk_size_gb", defaultTemplateDiskSizeGB, 0)
	diskType := f.Values["disk_type"]
	if diskType == "" {
		diskType = defaultTemplateDiskType
	}

	data.input = autoscale.TemplateInput{
		ProviderID:              provID,
		Name:                    name,
		Pool:                    pool,
		ScaleMode:               mode,
		Platforms:               platforms,
		Executors:               executors,
		CPU:                     cpu,
		MemoryBytes:             int64(math.Round(memGiB * float64(bytesPerGiB))),
		MaxJobs:                 maxJobs,
		Spot:                    parseBoolDefault(f.Values["spot"], true),
		HourlyCostUSD:           hourlyCost,
		Priority:                priority,
		MaxInstances:            maxInst,
		QueueGraceSeconds:       queueGrace,
		IdleTimeoutSeconds:      idleSec,
		FirstIdleTimeoutSeconds: firstIdleSec,
		MaxLifetimeSeconds:      maxLifeSec,
	}
	data.machineType = f.Values["machine_type"]
	data.image = f.Values["image"]
	data.diskSizeGB = int64(diskSizeGB)
	data.diskType = diskType
	data.zones = splitList(f.Values["zones"])
	data.externalIP = parseBoolDefault(f.Values["external_ip"], true)
	data.runnerDownload = f.Values["runner_download_url"]
	return f, data
}

func (d *Dashboard) postAutoscalingTemplate(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	f, data := readTemplateForm(r)
	if d.autoscale == nil {
		f.failText(formGeneral, rawText("弹性伸缩存储未初始化"))
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}
	if f.Failed() {
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	prov, err := d.autoscale.GetProvider(ctx, data.input.ProviderID)
	if err != nil {
		d.failAutoscalingForm(r, f, "provider_id", err)
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}
	drv, ok := d.cloud.Get(cloud.Kind(prov.Kind))
	if !ok {
		f.failText("provider_id", rawText("不支持的云厂商类型："+prov.Kind))
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	var tplCfg gcp.TemplateConfig
	if data.id > 0 {
		existing, err := d.autoscale.GetTemplate(ctx, data.id)
		if err != nil {
			d.failAutoscalingForm(r, f, formGeneral, err)
			d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
			return
		}
		if len(existing.ProviderConfig) > 0 {
			_ = json.Unmarshal(existing.ProviderConfig, &tplCfg)
		}
	}
	tplCfg.MachineType = data.machineType
	tplCfg.Image = data.image
	tplCfg.DiskSizeGB = data.diskSizeGB
	tplCfg.DiskType = data.diskType
	tplCfg.Zones = data.zones
	tplCfg.ExternalIP = new(data.externalIP)
	tplCfg.RunnerDownloadURL = data.runnerDownload

	cfgJSON, err := json.Marshal(tplCfg)
	if err != nil {
		d.serverError(w, r, err)
		return
	}
	if err := drv.ValidateTemplateConfig(cfgJSON); err != nil {
		f.failText(formGeneral, rawText(err.Error()))
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}
	data.input.ProviderConfig = cfgJSON

	var tpl *autoscale.CloudTemplate
	if data.id == 0 {
		tpl, err = d.autoscale.CreateTemplate(ctx, data.input)
	} else {
		tpl, err = d.autoscale.UpdateTemplate(ctx, data.id, data.input)
	}
	if err != nil {
		if isPGUniqueViolation(err) {
			f.failText("name", rawText(fmt.Sprintf("模板名称 %s 已存在", data.input.Name)))
		} else {
			d.failAutoscalingForm(r, f, formGeneral, err)
		}
		d.renderAutoscaling(w, r, f, http.StatusUnprocessableEntity)
		return
	}

	action := "autoscaling.template.create"
	flashID := msgAutoscalingTemplateCreated
	if data.id > 0 {
		action = "autoscaling.template.update"
		flashID = msgAutoscalingTemplateUpdated
	}
	d.auditBestEffort(ctx, se.Login, action, map[string]any{
		"id": tpl.ID, "name": tpl.Name, "provider_id": tpl.ProviderID, "scale_mode": string(tpl.ScaleMode),
	})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(flashID, strArg(argName, tpl.Name)))
}

func (d *Dashboard) postAutoscalingTemplateMode(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的模板 ID")))
		return
	}
	mode := autoscale.ScaleMode(strings.TrimSpace(lastFormValue(r, "scale_mode")))
	if !validScaleMode(mode) {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "扩容模式必须是 off、missing_only 或 auto")))
		return
	}
	tpl, err := d.autoscale.GetTemplate(ctx, id)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if err := d.autoscale.SetTemplateScaleMode(ctx, id, mode); err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.template.mode", map[string]any{"id": id, "name": tpl.Name, "scale_mode": string(mode)})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingTemplateMode, strArg(argName, tpl.Name), strArg(argMode, string(mode))))
}

func (d *Dashboard) postAutoscalingTemplateDelete(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的模板 ID")))
		return
	}
	var name string
	err := d.db.Tx(ctx, func(tx pgx.Tx) error {
		if qerr := tx.QueryRow(ctx, `SELECT name FROM cloud_templates WHERE id=$1 FOR UPDATE`, id).Scan(&name); errors.Is(qerr, pgx.ErrNoRows) {
			return autoscale.ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		var active int
		if qerr := tx.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
			WHERE template_id=$1 AND state IN ('creating','booting','online','draining','deleting')`, id).Scan(&active); qerr != nil {
			return qerr
		}
		if active > 0 {
			return fmt.Errorf("模板 %s 仍有 %d 台活跃弹性实例，请先将模板切换为 off 并等待或手动终止后再删除", name, active)
		}
		_, qerr := tx.Exec(ctx, `DELETE FROM cloud_templates WHERE id=$1`, id)
		return qerr
	})
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.template.delete", map[string]any{"id": id, "name": name})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingTemplateDeleted, strArg(argName, name)))
}

func (d *Dashboard) postAutoscalingInstanceTerminate(w http.ResponseWriter, r *http.Request, se *session) {
	ctx := r.Context()
	if d.autoscale == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "弹性伸缩存储未初始化")))
		return
	}
	id := pathID(r)
	if id <= 0 {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingActionFailed, strArg(argReason, "无效的实例 ID")))
		return
	}
	inst, err := d.autoscale.GetInstance(ctx, id)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if err := d.autoscale.DrainInstanceAndRunner(ctx, id, "manual"); err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	d.auditBestEffort(ctx, se.Login, "autoscaling.instance.terminate", map[string]any{"id": id, "name": inst.Name})
	d.kickHub()
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingInstanceDraining, strArg(argName, inst.Name)))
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

func validScaleMode(mode autoscale.ScaleMode) bool {
	switch mode {
	case autoscale.ScaleModeOff, autoscale.ScaleModeMissingOnly, autoscale.ScaleModeAuto:
		return true
	}
	return false
}

func parseIntField(f *formState, key string, def, minVal int) int {
	raw := f.Values[key]
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal {
		f.failText(key, rawText(fmt.Sprintf("%s 必须是不少于 %d 的整数", key, minVal)))
		return def
	}
	return v
}

func parsePositiveFloatField(f *formState, key, msg string) float64 {
	v, err := strconv.ParseFloat(f.Values[key], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		f.failText(key, rawText(msg))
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
		f.failText(key, rawText(key+" 不能为负数"))
		return def
	}
	return v
}

func isPGUniqueViolation(err error) bool {
	pe, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pe.Code == pgErrUniqueViolation
}
