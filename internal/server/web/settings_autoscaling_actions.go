package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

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
			Name:              data.name,
			Kind:              data.kind,
			Enabled:           new(data.enabled),
			MaxInstances:      new(data.maxInst),
			MaxIdleCacheDisks: data.maxIdleCacheDisks,
			ProjectID:         data.projectID,
			Network:           data.network,
			Subnetwork:        data.subnetwork,
			ClusterTag:        data.clusterTag,
			Credentials:       data.creds,
		}, se.Login)
	} else {
		res, err = d.admin.UpdateCloudProvider(ctx, data.id, "", admin.UpdateCloudProviderParams{
			Name:                   new(data.name),
			Kind:                   new(data.kind),
			Enabled:                new(data.enabled),
			MaxInstances:           new(data.maxInst),
			MaxIdleCacheDisks:      data.maxIdleCacheDisks,
			ClearMaxIdleCacheDisks: data.clearMaxIdleDisks,
			ProjectID:              new(data.projectID),
			Network:                new(data.network),
			Subnetwork:             new(data.subnetwork),
			ClusterTag:             new(data.clusterTag),
			Credentials:            data.creds,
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

func createCloudTemplateParams(data templateFormData) admin.CreateCloudTemplateParams {
	return admin.CreateCloudTemplateParams{
		ProviderID:                data.providerID,
		Name:                      data.name,
		Pool:                      data.pool,
		ScaleMode:                 data.scaleMode,
		Platforms:                 data.platforms,
		Executors:                 data.executors,
		CPU:                       data.cpu,
		MemoryBytes:               data.memoryBytes,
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
	}
}

func updateCloudTemplateParams(data templateFormData) admin.UpdateCloudTemplateParams {
	var networkTier *string
	if data.setNetworkTier {
		networkTier = new(data.networkTier)
	}
	return admin.UpdateCloudTemplateParams{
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
	}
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
		tpl, err = d.admin.CreateCloudTemplate(ctx, createCloudTemplateParams(data), se.Login)
	} else {
		tpl, err = d.admin.UpdateCloudTemplate(ctx, data.id, "", updateCloudTemplateParams(data), se.Login)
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

func (d *Dashboard) postAutoscalingDiskBudget(w http.ResponseWriter, r *http.Request, se *session) {
	raw := strings.TrimSpace(lastFormValue(r, "max_idle_cache_disks"))
	var limit *int
	if raw != "" && !strings.EqualFold(raw, "default") && !strings.EqualFold(raw, "auto") {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingErrDiskBudget))
			return
		}
		limit = &v
	}
	got, err := d.admin.SetAutoscaleGlobalDiskBudget(r.Context(), limit, se.Login)
	if err != nil {
		d.flashMsg(w, r, autoscalingURL, d.failureFlash(r, err, msgAutoscalingActionFailed, msgAutoscalingActionFailedRef))
		return
	}
	if got == nil {
		d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingDiskBudgetCleared))
		return
	}
	d.flashMsg(w, r, autoscalingURL, message(msgAutoscalingDiskBudgetUpdated, intArg(argCount, int64(*got))))
}

func (d *Dashboard) failAutoscalingForm(r *http.Request, f *formState, field string, err error) {
	f.failText(field, d.failureText(r, err))
}
