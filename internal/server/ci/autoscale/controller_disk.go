package autoscale

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func templateArchKey(platforms []string) string {
	if len(platforms) == 0 {
		return ""
	}
	return strings.TrimSpace(platforms[0])
}

type cacheDiskPoolKey struct {
	providerID       int64
	archKey          string
	diskType         string
	sizeGB           int
	legacyTemplateID int64
}

func cacheDiskPoolKeyForDisk(d CloudCacheDisk) cacheDiskPoolKey {
	archKey := strings.TrimSpace(d.ArchKey)
	if archKey == "" {
		return cacheDiskPoolKey{
			providerID:       d.ProviderID,
			diskType:         d.DiskType,
			sizeGB:           d.SizeGB,
			legacyTemplateID: d.TemplateID,
		}
	}
	return cacheDiskPoolKey{
		providerID: d.ProviderID,
		archKey:    archKey,
		diskType:   d.DiskType,
		sizeGB:     d.SizeGB,
	}
}

func (c *Controller) parseTemplateCacheConfig(provKind string, raw json.RawMessage) cloud.TemplateCacheConfig {
	drv, _ := c.registry.Get(cloud.Kind(provKind))
	return cloud.ParseTemplateCacheConfig(drv, raw)
}

func (c *Controller) cacheDiskMatchesTemplate(disk CloudCacheDisk, tpl CloudTemplate, hasTpl bool, provKind string) bool {
	if !hasTpl || !tpl.CacheDiskEnabled || disk.ProviderID != tpl.ProviderID || disk.SizeGB != tpl.CacheDiskSizeGB {
		return false
	}
	cfg := c.parseTemplateCacheConfig(provKind, tpl.ProviderConfig)
	if disk.DiskType != cfg.DiskType {
		return false
	}
	return slices.Contains(cfg.Zones, disk.Zone)
}

func (c *Controller) cacheDiskMatchesPool(disk CloudCacheDisk, cfgMaps *providerMaps) bool {
	archKey := strings.TrimSpace(disk.ArchKey)
	if archKey == "" {
		tpl, hasTpl := cfgMaps.tplByID[disk.TemplateID]
		provKind := ""
		if hasTpl {
			if prov, ok := cfgMaps.provByID[tpl.ProviderID]; ok {
				provKind = prov.Kind
			}
		}
		return c.cacheDiskMatchesTemplate(disk, tpl, hasTpl, provKind)
	}
	prov, ok := cfgMaps.provByID[disk.ProviderID]
	if !ok {
		return false
	}
	for _, tpl := range cfgMaps.templates {
		if tpl.ProviderID != disk.ProviderID || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != disk.SizeGB {
			continue
		}
		if templateArchKey(tpl.Platforms) != archKey {
			continue
		}
		cfg := c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		if disk.DiskType == cfg.DiskType && slices.Contains(cfg.Zones, disk.Zone) {
			return true
		}
	}
	return false
}

func (c *Controller) cacheDiskPoolCap(key cacheDiskPoolKey, cfgMaps *providerMaps) int {
	prov, ok := cfgMaps.provByID[key.providerID]
	if !ok {
		return 0
	}
	provCap := max(prov.MaxInstances, 0)
	if key.legacyTemplateID > 0 {
		tpl, hasTpl := cfgMaps.tplByID[key.legacyTemplateID]
		if !hasTpl || tpl.ProviderID != key.providerID || !tpl.CacheDiskEnabled {
			return 0
		}
		return min(max(tpl.MaxInstances, 0), provCap)
	}
	total := 0
	for _, tpl := range cfgMaps.templates {
		if tpl.ProviderID != key.providerID || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != key.sizeGB {
			continue
		}
		if templateArchKey(tpl.Platforms) != key.archKey {
			continue
		}
		cfg := c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		if cfg.DiskType != key.diskType {
			continue
		}
		total += max(tpl.MaxInstances, 0)
	}
	return min(total, provCap)
}

func orphanCreatingDisks(disks []CloudCacheDisk, active []CloudInstance) []CloudCacheDisk {
	activeIDs := make(map[int64]struct{}, len(active))
	for _, inst := range active {
		activeIDs[inst.ID] = struct{}{}
	}
	var orphans []CloudCacheDisk
	for _, d := range disks {
		if d.State != CacheDiskCreating || d.AttachedInstanceID == nil {
			continue
		}
		if _, ok := activeIDs[*d.AttachedInstanceID]; !ok {
			orphans = append(orphans, d)
		}
	}
	return orphans
}

func (p *reconcilePass) confirmPendingCacheDisks(ctx context.Context, cfgMaps *providerMaps, active []CloudInstance, nonTerminalDisks []CloudCacheDisk) error {
	activeByID := make(map[int64]CloudInstance, len(active))
	for _, inst := range active {
		activeByID[inst.ID] = inst
	}
	remoteCache := map[int64][]cloud.RemoteDisk{}
	failedProviders := map[int64]bool{}
	var errs []error

	for _, d := range nonTerminalDisks {
		if d.State != CacheDiskCreating || d.AttachedInstanceID == nil {
			continue
		}
		inst, ok := activeByID[*d.AttachedInstanceID]
		if !ok {
			continue
		}
		switch inst.State {
		case InstanceBooting, InstanceOnline, InstanceDraining:
		case InstanceDeleting:
			if inst.RunnerID == nil {
				continue
			}
		default:
			continue
		}
		if failedProviders[d.ProviderID] {
			continue
		}
		prov, ok := cfgMaps.provByID[d.ProviderID]
		if !ok {
			continue
		}
		remotes, cached := remoteCache[prov.ID]
		if !cached {
			cloudProv, err := p.openProvider(ctx, prov)
			if err != nil {
				failedProviders[prov.ID] = true
				p.c.log.Warn("补确认创建中缓存盘时打开云账号驱动失败，留待下轮重试", "disk", d.Name, "provider", prov.Name, "err", err)
				continue
			}
			diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
			if !ok {
				failedProviders[prov.ID] = true
				continue
			}
			listed, lerr := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: p.c.providerClusterTag(prov)})
			p.invalidateAfterCloudIO()
			if lerr != nil {
				failedProviders[prov.ID] = true
				p.c.log.Warn("补确认创建中缓存盘时列举远端磁盘失败，留待下轮重试", "disk", d.Name, "provider", prov.Name, "err", lerr)
				continue
			}
			remoteCache[prov.ID] = listed
			remotes = listed
		}
		found := false
		for _, r := range remotes {
			if r.Name != d.Name {
				continue
			}
			found = true
			if r.Zone == "" || r.ProviderRef == "" {
				p.c.log.Warn("远端缓存盘缺少可用区或引用，暂保留 creating 状态", "disk", d.Name, "provider", prov.Name)
				break
			}
			if cerr := p.store.ConfirmCacheDiskAttached(ctx, d.ID, r.Zone, r.ProviderRef); cerr != nil && !errors.Is(cerr, ErrInvalidTransition) && !errors.Is(cerr, ErrNotFound) {
				errs = append(errs, cerr)
				break
			}
			p.invalidateDisks()
			p.c.log.Info("已补确认创建中缓存数据盘云端挂载", "disk", d.Name, "instance", inst.Name, "zone", r.Zone)
			break
		}
		if !found {
			p.c.log.Warn("补确认时未在云端发现创建中缓存盘，暂保留 creating 状态", "disk", d.Name, "instance", inst.Name, "provider", prov.Name)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reconcileCacheDiskPolicy(ctx context.Context) error {
	disks, err := p.listNonTerminalCacheDisks(ctx)
	if err != nil || len(disks) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}

	var errs []error
	poolCount := map[cacheDiskPoolKey]int{}
	poolIdle := map[cacheDiskPoolKey][]CloudCacheDisk{}

	for _, d := range disks {
		key := cacheDiskPoolKeyForDisk(d)
		switch d.State {
		case CacheDiskCreating, CacheDiskAttached:
			poolCount[key]++
		case CacheDiskIdle:
			if !p.c.cacheDiskMatchesPool(d, cfgMaps) {
				p.invalidateDisks()
				if merr := p.store.MarkCacheDiskDeleting(ctx, d.ID, DiskDeletionConfigMismatch); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
					errs = append(errs, merr)
				}
				continue
			}
			poolCount[key]++
			poolIdle[key] = append(poolIdle[key], d)
		}
	}

	for key, idleDisks := range poolIdle {
		capLimit := p.c.cacheDiskPoolCap(key, cfgMaps)
		excess := poolCount[key] - capLimit
		if excess <= 0 {
			continue
		}
		slices.SortFunc(idleDisks, func(a, b CloudCacheDisk) int {
			if !a.LastUsedAt.Equal(b.LastUsedAt) {
				if a.LastUsedAt.Before(b.LastUsedAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.ID, b.ID)
		})
		for i := range min(excess, len(idleDisks)) {
			d := idleDisks[i]
			p.invalidateDisks()
			if merr := p.store.MarkCacheDiskDeleting(ctx, d.ID, DiskDeletionPoolCap); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
				errs = append(errs, merr)
				continue
			}
			p.c.log.Info("缓存数据盘超出共享池上限，标记销毁",
				"disk", d.Name, "provider_id", key.providerID, "arch_key", key.archKey,
				"disk_type", key.diskType, "size_gb", key.sizeGB, "pool_cap", capLimit,
				"zone", d.Zone, "last_used_at", d.LastUsedAt)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) setCacheDiskLastError(ctx context.Context, diskID int64, lastErr string) {
	if _, err := p.conn.Exec(ctx, `UPDATE cloud_cache_disks SET last_error=$2 WHERE id=$1 AND state='deleting'`, diskID, lastErr); err != nil {
		p.c.log.Warn("记录缓存数据盘最近错误失败", "disk_id", diskID, "err", err)
	}
}

func (p *reconcilePass) attachDeletingDiskCloudRef(ctx context.Context, diskID int64, zone, providerRef string) {
	if _, err := p.conn.Exec(ctx, `UPDATE cloud_cache_disks
		SET zone=coalesce(nullif(zone, ''), $2),
			provider_ref=coalesce(nullif(provider_ref, ''), $3)
		WHERE id=$1 AND state='deleting'`, diskID, zone, providerRef); err != nil {
		p.c.log.Warn("补写待删除缓存数据盘云端引用失败", "disk_id", diskID, "err", err)
	}
}

func (p *reconcilePass) reclaimDisks(ctx context.Context) error {
	disks, err := p.listDeletingCacheDisks(ctx)
	if err != nil || len(disks) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}

	var (
		errs        []error
		remoteCache = map[int64][]cloud.RemoteDisk{}
	)
	for _, d := range disks {
		if rerr := p.reclaimSingleDisk(ctx, cfgMaps, d, remoteCache); rerr != nil {
			errs = append(errs, rerr)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reclaimSingleDisk(ctx context.Context, cfgMaps *providerMaps, d CloudCacheDisk, remoteCache map[int64][]cloud.RemoteDisk) error {
	prov, ok := cfgMaps.provByID[d.ProviderID]
	if !ok {
		p.c.log.Error("待删除缓存数据盘所属云账号不存在", "disk", d.Name, "provider_id", d.ProviderID)
		return nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试删除缓存数据盘", "disk", d.Name, "provider", prov.Name, "err", err)
		p.setCacheDiskLastError(ctx, d.ID, err.Error())
		return nil
	}
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		p.c.log.Warn("云账号驱动不支持缓存数据盘接口，跳过删除", "disk", d.Name, "provider", prov.Name)
		return nil
	}
	clusterTag := p.c.providerClusterTag(prov)
	zone, ref, proceed, err := p.resolveDeletingDiskRef(ctx, cfgMaps, prov, diskProv, clusterTag, d, remoteCache)
	if err != nil || !proceed {
		return err
	}

	delErr := diskProv.DeleteDisk(ctx, cloud.DeleteDiskSpec{
		Name:        d.Name,
		Zone:        zone,
		ProviderRef: ref,
		ClusterTag:  clusterTag,
	})
	p.invalidateAfterCloudIO()
	if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
		p.c.log.Warn("删除云端缓存数据盘失败，将在下轮重试", "disk", d.Name, "zone", zone, "err", delErr)
		p.setCacheDiskLastError(ctx, d.ID, delErr.Error())
		return nil
	}
	if merr := p.store.MarkCacheDiskDeleted(ctx, d.ID, "", p.c.now()); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
		return merr
	}
	p.invalidateDisks()
	p.c.log.Info("已删除云端缓存数据盘", "disk", d.Name, "provider", prov.Name, "zone", zone)
	return p.reportCacheDiskUsage(ctx, cfgMaps, d)
}

func (p *reconcilePass) resolveDeletingDiskRef(
	ctx context.Context,
	cfgMaps *providerMaps,
	prov CloudProvider,
	diskProv cloud.CacheDiskProvider,
	clusterTag string,
	d CloudCacheDisk,
	remoteCache map[int64][]cloud.RemoteDisk,
) (zone, ref string, proceed bool, err error) {
	zone, ref = d.Zone, d.ProviderRef
	if zone != "" && ref != "" {
		return zone, ref, true, nil
	}
	remotes, cached := remoteCache[prov.ID]
	if !cached {
		listed, lerr := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
		p.invalidateAfterCloudIO()
		if lerr != nil {
			p.c.log.Warn("反查待删除缓存数据盘失败，将在下轮重试", "disk", d.Name, "provider", prov.Name, "err", lerr)
			p.setCacheDiskLastError(ctx, d.ID, lerr.Error())
			return "", "", false, nil
		}
		remoteCache[prov.ID] = listed
		remotes = listed
	}
	for _, r := range remotes {
		if r.Name == d.Name {
			zone = cmp.Or(zone, r.Zone)
			ref = cmp.Or(ref, r.ProviderRef)
			p.attachDeletingDiskCloudRef(ctx, d.ID, zone, ref)
			return zone, ref, true, nil
		}
	}
	reason := ""
	if d.LastError == "" {
		reason = "云端不存在待删除缓存数据盘"
	}
	if merr := p.store.MarkCacheDiskDeleted(ctx, d.ID, reason, p.c.now()); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
		return "", "", false, merr
	}
	p.invalidateDisks()
	p.c.log.Info("云端未发现待删除缓存数据盘，已标记为已删除", "disk", d.Name, "provider", prov.Name)
	return "", "", false, p.reportCacheDiskUsage(ctx, cfgMaps, d)
}

func (p *reconcilePass) reportCacheDiskUsage(ctx context.Context, cfgMaps *providerMaps, disk CloudCacheDisk) error {
	provKind, provName := "unknown", "unknown"
	if prov, ok := cfgMaps.provByID[disk.ProviderID]; ok {
		provKind, provName = prov.Kind, prov.Name
	}
	tplName := "unknown"
	spot := false
	if t, ok := cfgMaps.tplByID[disk.TemplateID]; ok {
		tplName = t.Name
		spot = t.Spot
	}
	_, err := p.store.RecordCacheDiskMonthlyUsage(ctx, CacheDiskUsageReportInput{
		DiskID:       disk.ID,
		ProviderKind: provKind,
		ProviderName: provName,
		TemplateName: tplName,
		Spot:         spot,
	})
	return err
}
