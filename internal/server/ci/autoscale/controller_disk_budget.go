package autoscale

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
)

type pendingDiskDemand struct {
	poolDemand map[cacheDiskPoolKey]int
	archDemand map[string]int
}

type evictionCandidate struct {
	disk        CloudCacheDisk
	schedulable bool
	rank        int
}

func isDiskInCooldown(d CloudCacheDisk, now time.Time) bool {
	return d.CooldownUntil != nil && d.CooldownUntil.After(now)
}

func providerIdleBudget(prov CloudProvider) int {
	if prov.MaxIdleCacheDisks != nil {
		return max(*prov.MaxIdleCacheDisks, 0)
	}
	return max(prov.MaxInstances, 0)
}

func diskWorkloadKey(d CloudCacheDisk) string {
	if ak := strings.TrimSpace(d.ArchKey); ak != "" {
		return ak
	}
	k := cacheDiskPoolKeyForDisk(d)
	return fmt.Sprintf("legacy:%d:%d:%s:%d", k.providerID, k.legacyTemplateID, k.diskType, k.sizeGB)
}

func templatePoolAndWorkloadKey(tpl CloudTemplate, diskType string) (cacheDiskPoolKey, string) {
	ak := templateArchKey(tpl.Platforms)
	if ak == "" {
		k := cacheDiskPoolKey{
			providerID:       tpl.ProviderID,
			diskType:         diskType,
			sizeGB:           tpl.CacheDiskSizeGB,
			legacyTemplateID: tpl.ID,
		}
		return k, fmt.Sprintf("legacy:%d:%d:%s:%d", k.providerID, k.legacyTemplateID, k.diskType, k.sizeGB)
	}
	k := cacheDiskPoolKey{
		providerID: tpl.ProviderID,
		archKey:    ak,
		diskType:   diskType,
		sizeGB:     tpl.CacheDiskSizeGB,
	}
	return k, ak
}

func compareDiskLastUsedDesc(a, b CloudCacheDisk) int {
	if !a.LastUsedAt.Equal(b.LastUsedAt) {
		if a.LastUsedAt.After(b.LastUsedAt) {
			return -1
		}
		return 1
	}
	return cmp.Compare(b.ID, a.ID)
}

func compareDiskLastUsedAsc(a, b CloudCacheDisk) int {
	if !a.LastUsedAt.Equal(b.LastUsedAt) {
		if a.LastUsedAt.Before(b.LastUsedAt) {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.ID, b.ID)
}

func compareEvictionCandidate(a, b evictionCandidate) int {
	if a.schedulable != b.schedulable {
		if !a.schedulable {
			return -1
		}
		return 1
	}
	if a.rank != b.rank {
		return cmp.Compare(b.rank, a.rank)
	}
	return compareDiskLastUsedAsc(a.disk, b.disk)
}

func (c *Controller) diskHasSchedulableTemplate(d CloudCacheDisk, cfgMaps *providerMaps) bool {
	prov, ok := cfgMaps.provByID[d.ProviderID]
	if !ok || !prov.Enabled {
		return false
	}
	archKey := strings.TrimSpace(d.ArchKey)
	if archKey == "" {
		tpl, hasTpl := cfgMaps.tplByID[d.TemplateID]
		if !hasTpl || tpl.ScaleMode == ScaleModeOff {
			return false
		}
		return c.cacheDiskMatchesTemplate(d, tpl, true, prov.Kind)
	}
	for _, tpl := range cfgMaps.templates {
		if tpl.ProviderID != d.ProviderID || tpl.ScaleMode == ScaleModeOff || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != d.SizeGB {
			continue
		}
		if templateArchKey(tpl.Platforms) != archKey {
			continue
		}
		cfg := c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		if d.DiskType == cfg.DiskType && slices.Contains(cfg.Zones, d.Zone) {
			return true
		}
	}
	return false
}

func (p *reconcilePass) loadPendingDiskDemand(ctx context.Context, cfgMaps *providerMaps) (pendingDiskDemand, error) {
	empty := pendingDiskDemand{
		poolDemand: map[cacheDiskPoolKey]int{},
		archDemand: map[string]int{},
	}
	enabled, err := p.store.GlobalEnabled(ctx)
	if err != nil || !enabled {
		return empty, err
	}
	jobs, err := cistore.QueryJobs(ctx, p.conn,
		`state='pending' AND kind='normal' AND EXISTS (SELECT 1 FROM runs r WHERE r.id=jobs.run_id AND r.state='active')`)
	if err != nil || len(jobs) == 0 {
		return empty, err
	}

	type schedulableTpl struct {
		runner      *scheduler.NativeRunner
		poolKey     cacheDiskPoolKey
		workloadKey string
	}
	var tpls []schedulableTpl
	poolCapByKey := map[cacheDiskPoolKey]int{}
	archCapByKey := map[string]int{}
	for _, tpl := range cfgMaps.templates {
		prov, ok := cfgMaps.provByID[tpl.ProviderID]
		if !ok || !prov.Enabled || tpl.ScaleMode == ScaleModeOff || !tpl.CacheDiskEnabled {
			continue
		}
		cfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		pk, wk := templatePoolAndWorkloadKey(tpl, cfg.DiskType)
		if _, seen := poolCapByKey[pk]; !seen {
			capLimit := p.c.cacheDiskPoolCap(pk, cfgMaps)
			poolCapByKey[pk] = capLimit
			archCapByKey[wk] += capLimit
		}
		tpls = append(tpls, schedulableTpl{
			runner: templateRunner(TemplateSnapshot{
				ID:          tpl.ID,
				ProviderID:  tpl.ProviderID,
				Name:        tpl.Name,
				Pool:        tpl.Pool,
				Platforms:   tpl.Platforms,
				Executors:   tpl.Executors,
				CPU:         tpl.CPU,
				MemoryBytes: tpl.MemoryBytes,
				Spot:        tpl.Spot,
			}),
			poolKey:     pk,
			workloadKey: wk,
		})
	}
	if len(tpls) == 0 {
		return empty, nil
	}

	activeInstances, err := p.listActiveInstances(ctx)
	if err != nil {
		return empty, err
	}
	inFlightByPool := map[cacheDiskPoolKey]int{}
	inFlightByArch := map[string]int{}
	for _, inst := range activeInstances {
		if inst.State != InstanceCreating && inst.State != InstanceBooting {
			continue
		}
		tpl, ok := cfgMaps.tplByID[inst.TemplateID]
		if !ok {
			continue
		}
		prov, ok := cfgMaps.provByID[tpl.ProviderID]
		if !ok {
			continue
		}
		cfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		pk, wk := templatePoolAndWorkloadKey(tpl, cfg.DiskType)
		inFlightByPool[pk]++
		inFlightByArch[wk]++
	}

	for _, job := range jobs {
		req := scheduler.RequirementsOf(job)
		matchedPools := map[cacheDiskPoolKey]bool{}
		matchedArchs := map[string]bool{}
		for _, st := range tpls {
			if !canAcceptNow(st.runner, req) {
				continue
			}
			matchedPools[st.poolKey] = true
			matchedArchs[st.workloadKey] = true
		}
		for pk := range matchedPools {
			empty.poolDemand[pk]++
		}
		for wk := range matchedArchs {
			empty.archDemand[wk]++
		}
	}
	for wk, n := range empty.archDemand {
		uncovered := max(n-inFlightByArch[wk], 0)
		empty.archDemand[wk] = min(uncovered, archCapByKey[wk])
	}
	for pk, n := range empty.poolDemand {
		wk := pk.archKey
		if wk == "" {
			wk = fmt.Sprintf("legacy:%d:%d:%s:%d", pk.providerID, pk.legacyTemplateID, pk.diskType, pk.sizeGB)
		}
		uncovered := max(n-inFlightByPool[pk], 0)
		empty.poolDemand[pk] = min(uncovered, empty.archDemand[wk], poolCapByKey[pk])
	}
	return empty, nil
}

func (p *reconcilePass) markDiskBudgetEvicted(ctx context.Context, d CloudCacheDisk, reason string, evicted map[int64]bool) error {
	p.invalidateDisks()
	err := p.store.MarkCacheDiskDeleting(ctx, d.ID, reason)
	if err == nil || errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) {
		evicted[d.ID] = true
		return nil
	}
	return err
}

func (p *reconcilePass) reconcileCacheDiskBudgets(ctx context.Context) error {
	disks, err := p.listNonTerminalCacheDisks(ctx)
	if err != nil || len(disks) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}

	now := p.c.now()
	evicted := map[int64]bool{}
	var errs []error

	// Layer 1：单池物理上限（creating + attached + idle <= poolCap）。
	if l1Err := p.evictPoolCapExcess(ctx, cfgMaps, disks, now, evicted); l1Err != nil {
		errs = append(errs, l1Err)
	}

	var (
		demand       pendingDiskDemand
		demandLoaded bool
	)
	ensureDemand := func() (pendingDiskDemand, error) {
		if demandLoaded {
			return demand, nil
		}
		d, derr := p.loadPendingDiskDemand(ctx, cfgMaps)
		if derr != nil {
			return d, derr
		}
		demand = d
		demandLoaded = true
		return demand, nil
	}

	// Layer 2：云账号级空闲缓存盘预算。
	if l2Err := p.evictProviderIdleBudgetExcess(ctx, cfgMaps, disks, now, evicted, ensureDemand); l2Err != nil {
		errs = append(errs, l2Err)
	}

	// Layer 3：跨账号全局空闲缓存盘预算。
	if l3Err := p.evictGlobalIdleBudgetExcess(ctx, cfgMaps, disks, now, evicted, ensureDemand); l3Err != nil {
		errs = append(errs, l3Err)
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) evictPoolCapExcess(
	ctx context.Context,
	cfgMaps *providerMaps,
	disks []CloudCacheDisk,
	now time.Time,
	evicted map[int64]bool,
) error {
	poolCount := map[cacheDiskPoolKey]int{}
	poolIdle := map[cacheDiskPoolKey][]CloudCacheDisk{}
	for _, d := range disks {
		if evicted[d.ID] {
			continue
		}
		key := cacheDiskPoolKeyForDisk(d)
		switch d.State {
		case CacheDiskCreating, CacheDiskAttached:
			poolCount[key]++
		case CacheDiskIdle:
			poolCount[key]++
			poolIdle[key] = append(poolIdle[key], d)
		}
	}

	var errs []error
	for key, idleDisks := range poolIdle {
		capLimit := p.c.cacheDiskPoolCap(key, cfgMaps)
		excess := poolCount[key] - capLimit
		if excess <= 0 {
			continue
		}
		slices.SortFunc(idleDisks, func(a, b CloudCacheDisk) int {
			ac, bc := isDiskInCooldown(a, now), isDiskInCooldown(b, now)
			if ac != bc {
				if !ac {
					return -1
				}
				return 1
			}
			return compareDiskLastUsedAsc(a, b)
		})
		for i := range min(excess, len(idleDisks)) {
			d := idleDisks[i]
			if err := p.markDiskBudgetEvicted(ctx, d, DiskDeletionPoolCap, evicted); err != nil {
				errs = append(errs, err)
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

func (p *reconcilePass) evictProviderIdleBudgetExcess(
	ctx context.Context,
	cfgMaps *providerMaps,
	disks []CloudCacheDisk,
	now time.Time,
	evicted map[int64]bool,
	ensureDemand func() (pendingDiskDemand, error),
) error {
	activeByPool := map[cacheDiskPoolKey]int{}
	idleByProv := map[int64][]CloudCacheDisk{}
	for _, d := range disks {
		if evicted[d.ID] {
			continue
		}
		switch d.State {
		case CacheDiskCreating, CacheDiskAttached:
			activeByPool[cacheDiskPoolKeyForDisk(d)]++
		case CacheDiskIdle:
			idleByProv[d.ProviderID] = append(idleByProv[d.ProviderID], d)
		}
	}

	provIDs := make([]int64, 0, len(idleByProv))
	for pid := range idleByProv {
		provIDs = append(provIDs, pid)
	}
	slices.Sort(provIDs)

	var errs []error
	for _, pid := range provIDs {
		prov, ok := cfgMaps.provByID[pid]
		if !ok {
			continue
		}
		budget := providerIdleBudget(prov)
		provIdle := idleByProv[pid]
		excess := len(provIdle) - budget
		if excess <= 0 {
			continue
		}
		demand, derr := ensureDemand()
		if derr != nil {
			errs = append(errs, derr)
			continue
		}

		byPool := map[cacheDiskPoolKey][]CloudCacheDisk{}
		var candidates []evictionCandidate
		for _, d := range provIdle {
			if !p.c.diskHasSchedulableTemplate(d, cfgMaps) {
				if !isDiskInCooldown(d, now) {
					candidates = append(candidates, evictionCandidate{
						disk:        d,
						schedulable: false,
						rank:        0,
					})
				}
				continue
			}
			pk := cacheDiskPoolKeyForDisk(d)
			byPool[pk] = append(byPool[pk], d)
		}

		for pk, poolDisks := range byPool {
			slices.SortFunc(poolDisks, compareDiskLastUsedDesc)
			activeInPool := activeByPool[pk]
			poolCap := p.c.cacheDiskPoolCap(pk, cfgMaps)
			protectN := min(demand.poolDemand[pk], poolCap)
			for idx, d := range poolDisks {
				if idx < protectN || isDiskInCooldown(d, now) {
					continue
				}
				candidates = append(candidates, evictionCandidate{
					disk:        d,
					schedulable: true,
					rank:        activeInPool + idx,
				})
			}
		}

		slices.SortFunc(candidates, compareEvictionCandidate)
		for i := range min(excess, len(candidates)) {
			c := candidates[i]
			if err := p.markDiskBudgetEvicted(ctx, c.disk, DiskDeletionAccountBudget, evicted); err != nil {
				errs = append(errs, err)
				continue
			}
			p.c.log.Info("缓存数据盘超出云账号空闲预算，标记销毁",
				"disk", c.disk.Name, "provider", prov.Name, "budget", budget,
				"pool_rank", c.rank, "schedulable", c.schedulable,
				"zone", c.disk.Zone, "last_used_at", c.disk.LastUsedAt)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) evictGlobalIdleBudgetExcess(
	ctx context.Context,
	cfgMaps *providerMaps,
	disks []CloudCacheDisk,
	now time.Time,
	evicted map[int64]bool,
	ensureDemand func() (pendingDiskDemand, error),
) error {
	globalBudget, err := p.store.GlobalMaxIdleCacheDisks(ctx)
	if err != nil || globalBudget == nil {
		return err
	}

	activeByArch := map[string]int{}
	var allIdle []CloudCacheDisk
	for _, d := range disks {
		if evicted[d.ID] {
			continue
		}
		switch d.State {
		case CacheDiskCreating, CacheDiskAttached:
			if prov, ok := cfgMaps.provByID[d.ProviderID]; ok && prov.Enabled {
				activeByArch[diskWorkloadKey(d)]++
			}
		case CacheDiskIdle:
			allIdle = append(allIdle, d)
		}
	}

	excess := len(allIdle) - max(*globalBudget, 0)
	if excess <= 0 {
		return nil
	}
	demand, derr := ensureDemand()
	if derr != nil {
		return derr
	}

	schedulableByArch := map[string][]CloudCacheDisk{}
	var candidates []evictionCandidate
	for _, d := range allIdle {
		if !p.c.diskHasSchedulableTemplate(d, cfgMaps) {
			if !isDiskInCooldown(d, now) {
				candidates = append(candidates, evictionCandidate{
					disk:        d,
					schedulable: false,
					rank:        0,
				})
			}
			continue
		}
		wk := diskWorkloadKey(d)
		schedulableByArch[wk] = append(schedulableByArch[wk], d)
	}

	for wk, archDisks := range schedulableByArch {
		slices.SortFunc(archDisks, compareDiskLastUsedDesc)
		activeAcross := activeByArch[wk]
		protectN := demand.archDemand[wk]
		for idx, d := range archDisks {
			if idx < protectN || isDiskInCooldown(d, now) {
				continue
			}
			candidates = append(candidates, evictionCandidate{
				disk:        d,
				schedulable: true,
				rank:        activeAcross + idx,
			})
		}
	}

	slices.SortFunc(candidates, compareEvictionCandidate)
	var errs []error
	for i := range min(excess, len(candidates)) {
		c := candidates[i]
		if err := p.markDiskBudgetEvicted(ctx, c.disk, DiskDeletionGlobalBudget, evicted); err != nil {
			errs = append(errs, err)
			continue
		}
		p.c.log.Info("缓存数据盘超出全局空闲预算，标记销毁",
			"disk", c.disk.Name, "provider_id", c.disk.ProviderID, "global_budget", *globalBudget,
			"global_arch_rank", c.rank, "schedulable", c.schedulable,
			"zone", c.disk.Zone, "last_used_at", c.disk.LastUsedAt)
	}
	return errors.Join(errs...)
}
