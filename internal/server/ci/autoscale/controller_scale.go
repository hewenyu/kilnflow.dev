package autoscale

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
)

func zoneFailureScore(h ZoneHealth, cutoff time.Time) int {
	score := 0
	if h.StockoutCount > 0 && h.LastStockoutAt != nil && !h.LastStockoutAt.Before(cutoff) {
		score += h.StockoutCount * zoneStockoutPenalty
	}
	if h.PreemptCount > 0 && h.LastPreemptAt != nil && !h.LastPreemptAt.Before(cutoff) {
		score += h.PreemptCount * zonePreemptPenalty
	}
	return score
}

func sortZonesByHealth(zones []string, health []ZoneHealth, now time.Time) []string {
	if len(zones) <= 1 || len(health) == 0 {
		return slices.Clone(zones)
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-zoneHealthWindow)
	scores := make(map[string]int, len(health))
	for _, h := range health {
		scores[h.Zone] = zoneFailureScore(h, cutoff)
	}
	sorted := slices.Clone(zones)
	slices.SortStableFunc(sorted, func(a, b string) int {
		return cmp.Compare(scores[a], scores[b])
	})
	return sorted
}

func (p *reconcilePass) scaleUp(ctx context.Context) error {
	enabled, err := p.store.GlobalEnabled(ctx)
	if err != nil || !enabled {
		return err
	}
	jobs, err := cistore.QueryJobs(ctx, p.conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil || len(jobs) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil || len(cfgMaps.templates) == 0 {
		return err
	}
	planIn, err := p.buildPlanInput(ctx, cfgMaps, jobs)
	if err != nil {
		return err
	}
	planOut := Plan(planIn)
	if len(planOut.Actions) > 0 || planOut.UncoveredJobs > 0 || planOut.SerialReuseCount > 0 {
		p.c.log.Info("弹性扩容规划完成",
			"policy", planIn.Policy,
			"pending_jobs", len(planIn.PendingJobs),
			"actions", len(planOut.Actions),
			"parallel_launches", planOut.ParallelLaunchCount,
			"serial_reuses", planOut.SerialReuseCount,
			"uncovered_jobs", planOut.UncoveredJobs,
			"incremental_cost_usd", planOut.TotalIncrementalCostUSD,
			"saved_seconds", planOut.TotalSavedSeconds,
			"estimated_makespan_sec", planOut.EstimatedMakespanSeconds,
		)
	}
	if len(planOut.Actions) == 0 {
		return nil
	}
	jobRepoByID := make(map[int64]int64, len(planIn.PendingJobs))
	for _, pj := range planIn.PendingJobs {
		jobRepoByID[pj.ID] = pj.RepoID
	}
	var errs []error
	for _, act := range planOut.Actions {
		p.c.log.Info("执行弹性扩容计划",
			"provider_id", act.ProviderID,
			"template_id", act.TemplateID,
			"count", act.Count,
			"trigger_reason", act.TriggerReason,
			"decision_kind", act.DecisionKind,
			"decision_reason", act.DecisionReason,
			"incremental_cost_usd", act.IncrementalCostUSD,
			"saved_seconds", act.SavedSeconds,
			"job_ids", act.JobIDs,
		)
		if err := p.executeScaleAction(ctx, cfgMaps, act, jobRepoByID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func preferRepoForAction(act ScaleAction, idx int, jobRepoByID map[int64]int64) int64 {
	if len(act.JobIDs) == 0 {
		return 0
	}
	if idx < len(act.JobIDs) {
		return jobRepoByID[act.JobIDs[idx]]
	}
	return jobRepoByID[act.JobIDs[0]]
}

func (p *reconcilePass) sortedCandidateZones(ctx context.Context, providerID, templateID int64, zones []string) []string {
	if len(zones) <= 1 {
		return slices.Clone(zones)
	}
	health, err := p.store.ListZoneHealth(ctx, providerID, templateID)
	if err != nil {
		p.c.log.Warn("读取可用区健康度失败，回退模板原序", "provider_id", providerID, "template_id", templateID, "err", err)
		return slices.Clone(zones)
	}
	return sortZonesByHealth(zones, health, p.c.now())
}

func (p *reconcilePass) recordZonesStockout(ctx context.Context, providerID, templateID int64, zones []string) {
	now := p.c.now()
	for _, z := range zones {
		if strings.TrimSpace(z) == "" {
			continue
		}
		if err := p.store.RecordZoneStockout(ctx, providerID, templateID, z, now); err != nil {
			p.c.log.Warn("记录可用区缺货健康度失败", "provider_id", providerID, "template_id", templateID, "zone", z, "err", err)
		}
	}
}

func (p *reconcilePass) recordZoneCreateSuccess(ctx context.Context, providerID, templateID int64, attemptedZones []string, chosenZone string) {
	now := p.c.now()
	if idx := slices.Index(attemptedZones, chosenZone); idx > 0 {
		p.recordZonesStockout(ctx, providerID, templateID, attemptedZones[:idx])
	}
	if strings.TrimSpace(chosenZone) == "" {
		return
	}
	if err := p.store.RecordZoneSuccess(ctx, providerID, templateID, chosenZone, now); err != nil {
		p.c.log.Warn("记录可用区成功健康度失败", "provider_id", providerID, "template_id", templateID, "zone", chosenZone, "err", err)
	}
}

func (p *reconcilePass) executeScaleAction(ctx context.Context, cfgMaps *providerMaps, act ScaleAction, jobRepoByID map[int64]int64) error {
	prov, ok := cfgMaps.provByID[act.ProviderID]
	if !ok {
		return nil
	}
	tpl, ok := cfgMaps.tplByID[act.TemplateID]
	if !ok {
		return nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		until := p.c.recordTemplateFailure(tpl.ID, defaultAuthCooldown)
		p.c.log.Warn("打开云账号驱动失败，模板进入冷却期", "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", err)
		_ = p.store.SetTemplateCooldown(ctx, tpl.ID, &until, err.Error())
		p.invalidateConfigMaps()
		return nil
	}
	platform := ""
	if len(tpl.Platforms) > 0 {
		platform = tpl.Platforms[0]
	}
	archKey := templateArchKey(tpl.Platforms)
	clusterTag := p.c.providerClusterTag(prov)
	tokenTTL := p.c.enrollTokenTTL()
	diskProv, supportsCacheDisk := cloudProv.(cloud.CacheDiskProvider)
	useCacheDisk := tpl.CacheDiskEnabled && supportsCacheDisk

	for idx := range act.Count {
		preferRepoID := preferRepoForAction(act, idx, jobRepoByID)
		var (
			succeeded bool
			stepErr   error
		)
		if useCacheDisk {
			succeeded, stepErr = p.createInstanceWithCacheDisk(ctx, prov, tpl, cloudProv, diskProv, platform, archKey, preferRepoID, clusterTag, tokenTTL, act.TriggerReason)
		} else {
			succeeded, stepErr = p.createInstanceWithoutCacheDisk(ctx, prov, tpl, cloudProv, platform, clusterTag, tokenTTL, act.TriggerReason)
		}
		if stepErr != nil {
			return stepErr
		}
		if !succeeded {
			return nil
		}
	}
	return nil
}

func (p *reconcilePass) createInstanceWithoutCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	platform, clusterTag string,
	tokenTTL time.Duration,
	triggerReason string,
) (bool, error) {
	tplCfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
	sortedZones := p.sortedCandidateZones(ctx, prov.ID, tpl.ID, tplCfg.Zones)

	name := generateInstanceName(tpl.Name)
	reqID := newUUIDv4()
	inst, rawToken, _, err := p.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID:                prov.ID,
		TemplateID:                tpl.ID,
		ExpectedProviderRevision:  prov.ConfigRevision,
		ExpectedTemplateRevision:  tpl.ConfigRevision,
		Name:                      name,
		Pool:                      tpl.Pool,
		RequestID:                 reqID,
		Spot:                      tpl.Spot,
		CPU:                       tpl.CPU,
		BootDiskSizeGB:            parseTemplateBootDiskSizeGB(tpl.ProviderConfig),
		HourlyCostUSD:             tpl.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
		MinBillingSeconds:         tpl.MinBillingSeconds,
		TriggerReason:             triggerReason,
		EnrollTokenTTL:            tokenTTL,
	})
	if errors.Is(err, ErrConfigChanged) {
		p.invalidateConfigMaps()
		p.c.log.Info("云账号或模板配置已变更，中止本次建机意图待下轮重算", "provider", prov.Name, "template", tpl.Name)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p.invalidateAfterCloudIO()
	res, createErr := cloudProv.CreateInstance(ctx, cloud.CreateSpec{
		Name:                    name,
		ClusterTag:              clusterTag,
		ProviderID:              prov.ID,
		TemplateID:              tpl.ID,
		Platform:                platform,
		Spot:                    tpl.Spot,
		RequestID:               reqID,
		TemplateConfig:          tpl.ProviderConfig,
		CandidateZones:          sortedZones,
		ServerURL:               p.c.cfg.PublicURL,
		EnrollToken:             rawToken,
		RunnerName:              name,
		IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
	})
	if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
		if adopted, ok := p.findCreatedRemote(ctx, cloudProv, clusterTag, name); ok {
			res = adopted
			createErr = nil
		}
	}
	if createErr == nil {
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, sortedZones, res.Zone)
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, inst.ID, name, res, triggerReason, ""); err != nil {
			return false, err
		}
		return true, nil
	}
	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, sortedZones)
	}
	return false, p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, createErr)
}

type cacheDiskReuseOutcome uint8

const (
	reuseSucceeded cacheDiskReuseOutcome = iota
	reuseContinue
	reuseStop
)

func (p *reconcilePass) createInstanceWithCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	diskProv cloud.CacheDiskProvider,
	platform, archKey string,
	preferRepoID int64,
	clusterTag string,
	tokenTTL time.Duration,
	triggerReason string,
) (bool, error) {
	tplCfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
	name := generateInstanceName(tpl.Name)
	reqID := newUUIDv4()
	inst, rawToken, _, err := p.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID:                prov.ID,
		TemplateID:                tpl.ID,
		ExpectedProviderRevision:  prov.ConfigRevision,
		ExpectedTemplateRevision:  tpl.ConfigRevision,
		Name:                      name,
		Pool:                      tpl.Pool,
		RequestID:                 reqID,
		Spot:                      tpl.Spot,
		CPU:                       tpl.CPU,
		BootDiskSizeGB:            parseTemplateBootDiskSizeGB(tpl.ProviderConfig),
		HourlyCostUSD:             tpl.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
		MinBillingSeconds:         tpl.MinBillingSeconds,
		TriggerReason:             triggerReason,
		EnrollTokenTTL:            tokenTTL,
	})
	if errors.Is(err, ErrConfigChanged) {
		p.invalidateConfigMaps()
		p.c.log.Info("云账号或模板配置已变更，中止本次建机意图待下轮重算", "provider", prov.Name, "template", tpl.Name)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p.invalidateAfterCloudIO()

	baseSpec := cloud.CreateSpec{
		Name:                    name,
		ClusterTag:              clusterTag,
		ProviderID:              prov.ID,
		TemplateID:              tpl.ID,
		Platform:                platform,
		Spot:                    tpl.Spot,
		TemplateConfig:          tpl.ProviderConfig,
		ServerURL:               p.c.cfg.PublicURL,
		EnrollToken:             rawToken,
		RunnerName:              name,
		IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
	}
	remainingZones := p.sortedCandidateZones(ctx, prov.ID, tpl.ID, tplCfg.Zones)
	maxAttempts := len(tplCfg.Zones) + cacheDiskReuseRetrySlack
	var lastErr error

	for attempt := range maxAttempts {
		if attempt > 0 {
			reqID = newUUIDv4()
			if uerr := p.store.UpdateInstanceRequestID(ctx, inst.ID, reqID); uerr != nil {
				return false, uerr
			}
		}

		disk, cerr := p.store.ClaimIdleCacheDiskForInstance(ctx, inst.ID, tpl.ID, archKey, tpl.CacheDiskSizeGB, tplCfg.DiskType, remainingZones, preferRepoID, p.c.now())
		if cerr != nil {
			return false, cerr
		}
		if disk != nil {
			outcome, createErr, dbErr := p.tryReuseCacheDisk(ctx, prov, tpl, cloudProv, baseSpec, inst.ID, reqID, disk, &remainingZones, triggerReason)
			if dbErr != nil {
				return false, dbErr
			}
			if outcome == reuseSucceeded {
				return true, nil
			}
			lastErr = createErr
			if outcome == reuseContinue {
				continue
			}
			break
		}

		succeeded, createErr, dbErr := p.tryCreateNewCacheDisk(ctx, prov, tpl, cloudProv, diskProv, baseSpec, inst.ID, reqID, archKey, tplCfg.DiskType, remainingZones, triggerReason)
		if dbErr != nil {
			return false, dbErr
		}
		if succeeded {
			return true, nil
		}
		lastErr = createErr
		break
	}

	if lastErr == nil {
		lastErr = errors.New("缓存数据盘选盘重试次数耗尽")
	}
	return false, p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, lastErr)
}

func (p *reconcilePass) tryReuseCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	baseSpec cloud.CreateSpec,
	instID int64,
	reqID string,
	disk *CloudCacheDisk,
	remainingZones *[]string,
	triggerReason string,
) (cacheDiskReuseOutcome, error, error) {
	spec := baseSpec
	spec.RequestID = reqID
	spec.CandidateZones = []string{disk.Zone}
	spec.CacheDisk = &cloud.CacheDiskAttachment{
		Name:        disk.Name,
		Zone:        disk.Zone,
		ProviderRef: disk.ProviderRef,
		DeviceName:  cloud.DefaultCacheDiskDeviceName,
		SizeGB:      int64(disk.SizeGB),
		DiskType:    disk.DiskType,
	}
	res, createErr := cloudProv.CreateInstance(ctx, spec)
	if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
		if adopted, ok := p.findCreatedRemote(ctx, cloudProv, spec.ClusterTag, spec.Name); ok {
			res = adopted
			createErr = nil
		}
	}
	if createErr == nil {
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, spec.CandidateZones, res.Zone)
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, disk.Name); err != nil {
			return reuseStop, nil, err
		}
		return reuseSucceeded, nil, nil
	}

	switch {
	case cloud.IsKind(createErr, cloud.ErrDiskInUse):
		until := p.c.now().Add(diskInUseCooldown)
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, &until, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		p.c.log.Info("缓存数据盘短暂占用中，已放回空闲并设置短冷却",
			"disk", disk.Name, "zone", disk.Zone, "cooldown_until", until, "err", createErr)
		return reuseContinue, createErr, nil
	case cloud.IsKind(createErr, cloud.ErrNotFound):
		if merr := p.store.MarkAttachedCacheDiskMissingDeleted(ctx, disk.ID, createErr.Error(), p.c.now()); merr != nil {
			return reuseStop, nil, merr
		}
		if _, berr := p.store.RecordCacheDiskMonthlyUsage(ctx, CacheDiskUsageReportInput{
			DiskID:       disk.ID,
			ProviderKind: prov.Kind,
			ProviderName: prov.Name,
			TemplateName: tpl.Name,
			Spot:         tpl.Spot,
		}); berr != nil {
			return reuseStop, nil, berr
		}
		p.c.log.Warn("缓存数据盘在云端已不存在，已标记为已删除并将继续尝试",
			"disk", disk.Name, "zone", disk.Zone, "err", createErr)
		return reuseContinue, createErr, nil
	case cloud.IsKind(createErr, cloud.ErrStockout), cloud.IsKind(createErr, cloud.ErrQuota):
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, []string{disk.Zone})
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		*remainingZones = slices.DeleteFunc(*remainingZones, func(z string) bool { return z == disk.Zone })
		p.c.log.Info("缓存数据盘所在可用区容量或配额不足，已放回空闲并回退其余可用区",
			"disk", disk.Name, "zone", disk.Zone, "remaining_zones", *remainingZones, "err", createErr)
		if len(*remainingZones) > 0 {
			return reuseContinue, createErr, nil
		}
		return reuseStop, createErr, nil
	default:
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		return reuseStop, createErr, nil
	}
}

func (p *reconcilePass) tryCreateNewCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	diskProv cloud.CacheDiskProvider,
	baseSpec cloud.CreateSpec,
	instID int64,
	reqID, archKey, diskType string,
	remainingZones []string,
	triggerReason string,
) (succeeded bool, createErr, dbErr error) {
	diskName := generateCacheDiskName(tpl.Name)
	newDisk, err := p.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID:       prov.ID,
		TemplateID:       tpl.ID,
		InstanceID:       instID,
		Name:             diskName,
		SizeGB:           tpl.CacheDiskSizeGB,
		DiskType:         diskType,
		ArchKey:          archKey,
		DiskGBMonthlyUSD: tpl.DiskGBMonthlyUSD,
	})
	if err != nil {
		return false, nil, err
	}

	spec := baseSpec
	spec.RequestID = reqID
	spec.CandidateZones = slices.Clone(remainingZones)
	spec.CacheDisk = &cloud.CacheDiskAttachment{
		Name:       diskName,
		DeviceName: cloud.DefaultCacheDiskDeviceName,
		SizeGB:     int64(tpl.CacheDiskSizeGB),
		DiskType:   diskType,
	}
	res, createErr := cloudProv.CreateInstance(ctx, spec)
	if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
		if adopted, ok := p.findCreatedRemote(ctx, cloudProv, spec.ClusterTag, spec.Name); ok {
			res = adopted
			createErr = nil
		}
	}
	if createErr == nil {
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, spec.CandidateZones, res.Zone)
		if err := p.confirmNewCacheDiskAttached(ctx, diskProv, spec.ClusterTag, newDisk.ID, spec.Name, diskName, res); err != nil {
			return false, nil, err
		}
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, diskName); err != nil {
			return false, nil, err
		}
		return true, nil, nil
	}

	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, spec.CandidateZones)
	}
	if err := p.cleanupFailedNewDisk(ctx, diskProv, spec.ClusterTag, newDisk, createErr); err != nil {
		return false, nil, err
	}
	return false, createErr, nil
}

func (p *reconcilePass) confirmNewCacheDiskAttached(
	ctx context.Context,
	diskProv cloud.CacheDiskProvider,
	clusterTag string,
	diskID int64,
	instName, diskName string,
	res cloud.CreateResult,
) error {
	diskZone := res.Zone
	diskRef := res.DiskProviderRef
	if diskRef == "" {
		if remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, clusterTag, diskName); lerr == nil && found {
			diskZone = cmp.Or(diskZone, remote.Zone)
			diskRef = remote.ProviderRef
		}
	}
	if diskZone == "" || diskRef == "" {
		p.c.log.Warn("创建实例成功但未能补全缓存数据盘云端引用，暂保留 creating 状态等待后续核实",
			"instance", instName, "disk", diskName, "zone", diskZone)
		return nil
	}
	return p.store.ConfirmCacheDiskAttached(ctx, diskID, diskZone, diskRef)
}

func (p *reconcilePass) cleanupFailedNewDisk(ctx context.Context, diskProv cloud.CacheDiskProvider, clusterTag string, disk *CloudCacheDisk, createErr error) error {
	if cloud.IsKind(createErr, cloud.ErrTransient) {
		remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, clusterTag, disk.Name)
		if lerr != nil {
			return p.store.DetachCacheDiskForDeleting(ctx, disk.ID, "", "", "建机与反查缓存盘均遇瞬态错误，转待清理核实")
		}
		if found {
			p.c.log.Warn("建机遇瞬态错误但云端已建出缓存数据盘，已转入待销毁",
				"disk", disk.Name, "zone", remote.Zone, "err", createErr)
			return p.store.DetachCacheDiskForDeleting(ctx, disk.ID, remote.Zone, remote.ProviderRef, "建机瞬态异常但远端已建出缓存盘，转待清理")
		}
	}
	return p.store.MarkCacheDiskFailed(ctx, disk.ID, createErr.Error(), p.c.now())
}

func (p *reconcilePass) finalizeCreatedInstance(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	instID int64,
	name string,
	res cloud.CreateResult,
	triggerReason, cacheDiskName string,
) error {
	if merr := p.store.MarkInstanceBooting(ctx, instID, res.Zone, res.ProviderRef); errors.Is(merr, ErrInvalidTransition) {
		if aerr := p.store.AttachInstanceCloudRef(ctx, instID, res.Zone, res.ProviderRef); aerr != nil {
			return aerr
		}
	} else if merr != nil {
		return merr
	}
	p.c.clearTemplateFailure(tpl.ID)
	if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, nil, ""); cerr != nil {
		return cerr
	}
	if cacheDiskName != "" {
		p.c.log.Info("已创建云端弹性实例并挂载缓存数据盘",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason, "cache_disk", cacheDiskName)
		return nil
	}
	p.c.log.Info("已创建云端弹性实例", "instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason)
	return nil
}

func (p *reconcilePass) failCreatedInstance(ctx context.Context, prov CloudProvider, tpl CloudTemplate, instID int64, name string, createErr error) error {
	if ferr := p.store.MarkInstanceFailedAt(ctx, instID, reasonCreateFailed, createErr.Error(), p.c.now()); ferr != nil {
		return ferr
	}
	if _, uerr := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:   instID,
		ProviderKind: prov.Kind,
		ProviderName: prov.Name,
		TemplateName: tpl.Name,
		Failed:       true,
	}); uerr != nil {
		return uerr
	}
	if cloud.IsKind(createErr, cloud.ErrDiskInUse) {
		p.c.log.Warn("缓存数据盘持续占用导致选盘重试耗尽，本次不触发模板冷却",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "err", createErr)
		return nil
	}
	base := p.c.cooldownBaseFor(createErr)
	until := p.c.recordTemplateFailure(tpl.ID, base)
	if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, &until, createErr.Error()); cerr != nil {
		return cerr
	}
	p.c.log.Warn("创建云端实例失败，模板进入冷却期",
		"instance", name, "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", createErr)
	return nil
}

func (c *Controller) cooldownBaseFor(err error) time.Duration {
	switch {
	case cloud.IsKind(err, cloud.ErrStockout), cloud.IsKind(err, cloud.ErrQuota):
		return c.cfg.StockoutCooldown
	case cloud.IsKind(err, cloud.ErrAuth), cloud.IsKind(err, cloud.ErrInvalidConfig):
		return defaultAuthCooldown
	default:
		return defaultTransientCooldown
	}
}

func (p *reconcilePass) findCreatedRemote(ctx context.Context, cloudProv cloud.Provider, clusterTag, name string) (cloud.CreateResult, bool) {
	res, found, err := p.lookupCreatedRemote(ctx, cloudProv, clusterTag, name)
	if err != nil {
		return cloud.CreateResult{}, false
	}
	return res, found
}

func (p *reconcilePass) lookupCreatedRemote(ctx context.Context, cloudProv cloud.Provider, clusterTag, name string) (cloud.CreateResult, bool, error) {
	remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		return cloud.CreateResult{}, false, err
	}
	for _, r := range remotes {
		if r.Name == name {
			return cloud.CreateResult{Zone: r.Zone, ProviderRef: r.ProviderRef}, true, nil
		}
	}
	return cloud.CreateResult{}, false, nil
}

func (p *reconcilePass) lookupRemoteDisk(ctx context.Context, diskProv cloud.CacheDiskProvider, clusterTag, name string) (cloud.RemoteDisk, bool, error) {
	remotes, err := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		return cloud.RemoteDisk{}, false, err
	}
	for _, r := range remotes {
		if r.Name == name {
			return r, true, nil
		}
	}
	return cloud.RemoteDisk{}, false, nil
}
