package autoscale

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
)

const maxScaleFailoverExtraRounds = 4

type zoneFallbackStep struct {
	zone   string
	reason string
	err    error
}

type zoneFallbackTracker struct {
	steps []zoneFallbackStep
}

func fallbackReasonForErr(err error) string {
	switch {
	case cloud.IsKind(err, cloud.ErrStockout):
		return string(cloud.ErrStockout)
	case cloud.IsKind(err, cloud.ErrQuota):
		return string(cloud.ErrQuota)
	case cloud.IsKind(err, cloud.ErrAuth):
		return string(cloud.ErrAuth)
	case cloud.IsKind(err, cloud.ErrInvalidConfig):
		return string(cloud.ErrInvalidConfig)
	case cloud.IsKind(err, cloud.ErrDiskInUse):
		return string(cloud.ErrDiskInUse)
	case cloud.IsKind(err, cloud.ErrNotFound):
		return string(cloud.ErrNotFound)
	case cloud.IsKind(err, cloud.ErrTransient):
		return string(cloud.ErrTransient)
	default:
		return "error"
	}
}

func (t *zoneFallbackTracker) record(zone, reason string, err error) {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return
	}
	if reason == "" {
		reason = fallbackReasonForErr(err)
	}
	t.steps = append(t.steps, zoneFallbackStep{zone: zone, reason: reason, err: err})
}

func (t *zoneFallbackTracker) recordSkippedZones(attempted []string, chosenZone string) {
	idx := slices.Index(attempted, chosenZone)
	if idx <= 0 {
		return
	}
	for _, z := range attempted[:idx] {
		t.record(z, string(cloud.ErrStockout), nil)
	}
}

func (t *zoneFallbackTracker) recordFailedZones(attempted []string, err error) {
	reason := fallbackReasonForErr(err)
	for _, z := range attempted {
		t.record(z, reason, err)
	}
}

func (t *zoneFallbackTracker) formatSteps() string {
	if t == nil || len(t.steps) == 0 {
		return ""
	}
	parts := make([]string, 0, len(t.steps))
	for _, s := range t.steps {
		parts = append(parts, fmt.Sprintf("%s(%s)", s.zone, s.reason))
	}
	return strings.Join(parts, " -> ")
}

func (t *zoneFallbackTracker) successNote(chosenZone string) string {
	if t == nil || len(t.steps) == 0 {
		return ""
	}
	base := t.formatSteps()
	chosenZone = strings.TrimSpace(chosenZone)
	if chosenZone == "" {
		return base
	}
	return base + " -> " + chosenZone
}

func (t *zoneFallbackTracker) failureNote() string {
	return t.formatSteps()
}

func (t *zoneFallbackTracker) failureError(lastErr error) string {
	note := t.failureNote()
	if note == "" {
		return lastErr.Error()
	}
	return fmt.Sprintf("已尝试可用区 %s：%v", note, lastErr)
}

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

	maxExtraRounds := min(len(cfgMaps.templates), maxScaleFailoverExtraRounds)
	cooledTemplates := map[int64]bool{}
	var errs []error

	for round := 0; ; round++ {
		planIn, err := p.buildPlanInput(ctx, cfgMaps, jobs)
		if err != nil {
			errs = append(errs, err)
			break
		}
		planOut := Plan(planIn)
		if len(planOut.Actions) > 0 || planOut.UncoveredJobs > 0 {
			p.c.log.Info("弹性扩容规划完成",
				"round", round,
				"pending_jobs", len(planIn.PendingJobs),
				"actions", len(planOut.Actions),
				"uncovered_jobs", planOut.UncoveredJobs,
			)
		}
		if len(planOut.Actions) == 0 {
			break
		}
		jobRepoByID := make(map[int64]int64, len(planIn.PendingJobs))
		for _, pj := range planIn.PendingJobs {
			jobRepoByID[pj.ID] = pj.RepoID
		}
		newCooldown := false
		for _, act := range planOut.Actions {
			p.c.log.Info("执行弹性扩容计划",
				"provider_id", act.ProviderID,
				"template_id", act.TemplateID,
				"count", act.Count,
				"trigger_reason", act.TriggerReason,
				"job_ids", act.JobIDs,
			)
			cooledDown, err := p.executeScaleAction(ctx, cfgMaps, act, jobRepoByID)
			if err != nil {
				errs = append(errs, err)
			}
			if cooledDown && !cooledTemplates[act.TemplateID] {
				cooledTemplates[act.TemplateID] = true
				newCooldown = true
			}
		}
		if !newCooldown || round >= maxExtraRounds || ctx.Err() != nil {
			break
		}
		p.invalidateAfterCloudIO()
		jobs, err = cistore.QueryJobs(ctx, p.conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if len(jobs) == 0 {
			break
		}
		cfgMaps, err = p.loadConfigMaps(ctx)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if len(cfgMaps.templates) == 0 {
			break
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

func (p *reconcilePass) executeScaleAction(ctx context.Context, cfgMaps *providerMaps, act ScaleAction, jobRepoByID map[int64]int64) (bool, error) {
	prov, ok := cfgMaps.provByID[act.ProviderID]
	if !ok {
		return false, nil
	}
	tpl, ok := cfgMaps.tplByID[act.TemplateID]
	if !ok {
		return false, nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		until := p.c.recordTemplateFailure(tpl.ID, defaultAuthCooldown)
		p.c.log.Warn("打开云账号驱动失败，模板进入冷却期", "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", err)
		_ = p.store.SetTemplateCooldown(ctx, tpl.ID, &until, err.Error())
		p.invalidateConfigMaps()
		return true, nil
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
			succeeded  bool
			cooledDown bool
			stepErr    error
		)
		if useCacheDisk {
			succeeded, cooledDown, stepErr = p.createInstanceWithCacheDisk(ctx, prov, tpl, cloudProv, diskProv, platform, archKey, preferRepoID, clusterTag, tokenTTL, act.TriggerReason)
		} else {
			succeeded, cooledDown, stepErr = p.createInstanceWithoutCacheDisk(ctx, prov, tpl, cloudProv, platform, clusterTag, tokenTTL, act.TriggerReason)
		}
		if stepErr != nil {
			return cooledDown, stepErr
		}
		if !succeeded {
			return cooledDown, nil
		}
	}
	return false, nil
}

func (p *reconcilePass) createInstanceWithoutCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	platform, clusterTag string,
	tokenTTL time.Duration,
	triggerReason string,
) (bool, bool, error) {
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
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	p.invalidateAfterCloudIO()
	var fallback zoneFallbackTracker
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
		fallback.recordSkippedZones(sortedZones, res.Zone)
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, sortedZones, res.Zone)
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, inst.ID, name, res, triggerReason, "", fallback.successNote(res.Zone)); err != nil {
			return false, false, err
		}
		return true, false, nil
	}
	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, sortedZones)
		fallback.recordFailedZones(sortedZones, createErr)
	}
	cooledDown, ferr := p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, createErr, &fallback)
	return false, cooledDown, ferr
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
) (bool, bool, error) {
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
		return false, false, nil
	}
	if err != nil {
		return false, false, err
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
	var (
		fallback zoneFallbackTracker
		lastErr  error
	)

	for attempt := range maxAttempts {
		if attempt > 0 {
			reqID = newUUIDv4()
			if uerr := p.store.UpdateInstanceRequestID(ctx, inst.ID, reqID); uerr != nil {
				return false, false, uerr
			}
		}

		disk, cerr := p.store.ClaimIdleCacheDiskForInstance(ctx, inst.ID, tpl.ID, archKey, tpl.CacheDiskSizeGB, tplCfg.DiskType, remainingZones, preferRepoID, p.c.now())
		if cerr != nil {
			return false, false, cerr
		}
		if disk != nil {
			outcome, createErr, dbErr := p.tryReuseCacheDisk(ctx, prov, tpl, cloudProv, baseSpec, inst.ID, reqID, disk, &remainingZones, &fallback, triggerReason)
			if dbErr != nil {
				return false, false, dbErr
			}
			if outcome == reuseSucceeded {
				return true, false, nil
			}
			lastErr = createErr
			if outcome == reuseContinue {
				continue
			}
			break
		}

		succeeded, createErr, dbErr := p.tryCreateNewCacheDisk(ctx, prov, tpl, cloudProv, diskProv, baseSpec, inst.ID, reqID, archKey, tplCfg.DiskType, remainingZones, &fallback, triggerReason)
		if dbErr != nil {
			return false, false, dbErr
		}
		if succeeded {
			return true, false, nil
		}
		lastErr = createErr
		break
	}

	if lastErr == nil {
		lastErr = errors.New("缓存数据盘选盘重试次数耗尽")
	}
	cooledDown, ferr := p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, lastErr, &fallback)
	return false, cooledDown, ferr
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
	fallback *zoneFallbackTracker,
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
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, disk.Name, fallback.successNote(res.Zone)); err != nil {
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
		fallback.record(disk.Zone, fallbackReasonForErr(createErr), createErr)
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, ""); rerr != nil {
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
		if len(fallback.steps) > 0 {
			fallback.record(disk.Zone, fallbackReasonForErr(createErr), createErr)
		}
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, ""); rerr != nil {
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
	fallback *zoneFallbackTracker,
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
		fallback.recordSkippedZones(spec.CandidateZones, res.Zone)
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, spec.CandidateZones, res.Zone)
		if err := p.confirmNewCacheDiskAttached(ctx, diskProv, spec.ClusterTag, newDisk.ID, spec.Name, diskName, res); err != nil {
			return false, nil, err
		}
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, diskName, fallback.successNote(res.Zone)); err != nil {
			return false, nil, err
		}
		return true, nil, nil
	}

	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, spec.CandidateZones)
		fallback.recordFailedZones(spec.CandidateZones, createErr)
	} else if len(fallback.steps) > 0 && len(spec.CandidateZones) > 0 {
		fallback.record(spec.CandidateZones[0], fallbackReasonForErr(createErr), createErr)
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
	triggerReason, cacheDiskName, zoneFallbackNote string,
) error {
	if merr := p.store.MarkInstanceBootingWithFallbackNote(ctx, instID, res.Zone, res.ProviderRef, zoneFallbackNote); errors.Is(merr, ErrInvalidTransition) {
		if aerr := p.store.AttachInstanceCloudRefWithFallbackNote(ctx, instID, res.Zone, res.ProviderRef, zoneFallbackNote); aerr != nil {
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
			"instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason, "cache_disk", cacheDiskName, "zone_fallback_note", zoneFallbackNote)
		return nil
	}
	p.c.log.Info("已创建云端弹性实例", "instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason, "zone_fallback_note", zoneFallbackNote)
	return nil
}

func (p *reconcilePass) failCreatedInstance(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	instID int64,
	name string,
	createErr error,
	fallback *zoneFallbackTracker,
) (bool, error) {
	note := fallback.failureNote()
	errMsg := fallback.failureError(createErr)
	if ferr := p.store.MarkInstanceFailedAtWithFallbackNote(ctx, instID, reasonCreateFailed, errMsg, note, p.c.now()); errors.Is(ferr, ErrInvalidTransition) {
		p.c.log.Info("云端实例已离开 creating 状态，忽略迟到的建机失败回写",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "err", createErr)
		return false, nil
	} else if ferr != nil {
		return false, ferr
	}
	if _, uerr := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:   instID,
		ProviderKind: prov.Kind,
		ProviderName: prov.Name,
		TemplateName: tpl.Name,
		Failed:       true,
	}); uerr != nil {
		return false, uerr
	}
	if cloud.IsKind(createErr, cloud.ErrDiskInUse) {
		p.c.log.Warn("缓存数据盘持续占用导致选盘重试耗尽，本次不触发模板冷却",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "err", createErr)
		return false, nil
	}
	base := p.c.cooldownBaseFor(createErr)
	until := p.c.recordTemplateFailure(tpl.ID, base)
	if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, &until, errMsg); cerr != nil {
		return false, cerr
	}
	p.invalidateConfigMaps()
	p.c.log.Warn("创建云端实例失败，模板进入冷却期",
		"instance", name, "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", createErr)
	return true, nil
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
