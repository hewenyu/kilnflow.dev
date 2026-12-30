package autoscale

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type runnerRuntimeInfo struct {
	lastSeen       *time.Time
	lastFinishedAt *time.Time
	running        int
}

type fastIdleDemand struct {
	reqs        []scheduler.Requirements
	runnerSpecs map[int64]*scheduler.NativeRunner
}

func (p *reconcilePass) loadRunnerRuntime(ctx context.Context, active []CloudInstance) (map[int64]runnerRuntimeInfo, error) {
	ids := make([]int64, 0, len(active))
	for _, inst := range active {
		if inst.RunnerID != nil {
			ids = append(ids, *inst.RunnerID)
		}
	}
	info := make(map[int64]runnerRuntimeInfo, len(ids))
	if len(ids) == 0 {
		return info, nil
	}
	rows, err := p.conn.Query(ctx, `SELECT id, last_seen_at FROM runners WHERE id=ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var lastSeen *time.Time
		if err := rows.Scan(&id, &lastSeen); err != nil {
			rows.Close()
			return nil, err
		}
		info[id] = runnerRuntimeInfo{lastSeen: lastSeen}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rrows, err := p.conn.Query(ctx, `SELECT a.runner_id, count(*)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
		WHERE j.state='running' AND a.runner_id=ANY($1)
		GROUP BY a.runner_id`, ids)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var id int64
		var n int
		if err := rrows.Scan(&id, &n); err != nil {
			rrows.Close()
			return nil, err
		}
		st := info[id]
		st.running = n
		info[id] = st
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	frows, err := p.conn.Query(ctx, `SELECT runner_id, max(finished_at)
		FROM attempts
		WHERE runner_id=ANY($1) AND finished_at IS NOT NULL
		GROUP BY runner_id`, ids)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var id int64
		var finishedAt *time.Time
		if err := frows.Scan(&id, &finishedAt); err != nil {
			return nil, err
		}
		st := info[id]
		st.lastFinishedAt = finishedAt
		info[id] = st
	}
	return info, frows.Err()
}

func (p *reconcilePass) loadFastIdleDemand(ctx context.Context, runnerIDs []int64) (*fastIdleDemand, error) {
	jobs, err := cistore.QueryJobs(ctx, p.conn,
		`state IN ('pending','waiting') AND kind='normal' AND EXISTS (SELECT 1 FROM runs r WHERE r.id=jobs.run_id AND r.state='active')`)
	if err != nil {
		return nil, err
	}
	reqs := make([]scheduler.Requirements, 0, len(jobs))
	for _, job := range jobs {
		reqs = append(reqs, scheduler.RequirementsOf(job))
	}
	specs := make(map[int64]*scheduler.NativeRunner, len(runnerIDs))
	if len(reqs) == 0 || len(runnerIDs) == 0 {
		return &fastIdleDemand{reqs: reqs, runnerSpecs: specs}, nil
	}
	rows, err := p.conn.Query(ctx, `SELECT r.id, r.name, c.pool, c.ephemeral, c.spot, c.platforms, c.executors, c.capacity
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		WHERE r.id=ANY($1)`, runnerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			nr     scheduler.NativeRunner
			capRaw []byte
		)
		if err := rows.Scan(&nr.ID, &nr.Name, &nr.Pool, &nr.Ephemeral, &nr.Spot, &nr.Platforms, &nr.Executors, &capRaw); err != nil {
			return nil, err
		}
		nr.Online = true
		nr.Used = map[string]store.Resources{}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				nr.Cap = &rc
			}
		}
		specs[nr.ID] = &nr
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &fastIdleDemand{reqs: reqs, runnerSpecs: specs}, nil
}

func emptyRunnerForInstance(inst CloudInstance, tpl CloudTemplate, runnerSpecs map[int64]*scheduler.NativeRunner) *scheduler.NativeRunner {
	fallback := templateRunner(TemplateSnapshot{
		ID:              tpl.ID,
		ProviderID:      tpl.ProviderID,
		Name:            tpl.Name,
		Pool:            tpl.Pool,
		Platforms:       tpl.Platforms,
		Executors:       tpl.Executors,
		CPU:             tpl.CPU,
		MemoryBytes:     tpl.MemoryBytes,
		MaxJobs:         tpl.MaxJobs,
		NominalCapacity: tpl.NominalCapacity,
		Spot:            tpl.Spot,
	})
	if inst.RunnerID == nil {
		return fallback
	}
	raw, ok := runnerSpecs[*inst.RunnerID]
	if !ok {
		return fallback
	}
	nr := *raw
	nr.Online = true
	nr.Drain = false
	nr.Running = 0
	nr.Exclusive = 0
	nr.Used = map[string]store.Resources{}
	if nr.Pool == "" {
		nr.Pool = fallback.Pool
	}
	if len(nr.Platforms) == 0 {
		nr.Platforms = fallback.Platforms
	}
	if len(nr.Executors) == 0 {
		nr.Executors = fallback.Executors
	}
	if nr.Cap == nil {
		nr.Cap = fallback.Cap
	}
	return &nr
}

func hasMatchingDemand(emptyRunner *scheduler.NativeRunner, reqs []scheduler.Requirements) bool {
	for _, req := range reqs {
		if canAcceptNow(emptyRunner, req) {
			return true
		}
	}
	return false
}

type reclaimAction uint8

const (
	reclaimNone reclaimAction = iota
	reclaimDrain
	reclaimDelete
)

func (c *Controller) reclaimDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	rt map[int64]runnerRuntimeInfo,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	var (
		info      runnerRuntimeInfo
		hasRunner bool
	)
	if inst.RunnerID != nil {
		info, hasRunner = rt[*inst.RunnerID]
	}
	switch inst.State {
	case InstanceDraining:
		if info.running == 0 || inst.TerminationReason == reasonPreempted {
			return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
		}
	case InstanceDeleting:
		return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
	case InstanceCreating, InstanceBooting:
		if now.Sub(inst.CreatedAt) > c.cfg.BootTimeout {
			return reclaimDelete, reasonBootTimeout
		}
	case InstanceOnline:
		return c.reclaimOnlineDecision(inst, tpl, hasTpl, info, hasRunner, demand, now)
	}
	return reclaimNone, ""
}

func (c *Controller) reclaimOnlineDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	info runnerRuntimeInfo,
	hasRunner bool,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	if info.running == 0 && inst.TerminationReason == reasonPreempted {
		return reclaimDelete, reasonPreempted
	}
	ref := inst.CreatedAt
	if inst.BootedAt != nil {
		ref = *inst.BootedAt
	}
	maxLifeSec := defaultMaxLifetimeSec
	idleSec := defaultIdleTimeoutSec
	if hasTpl {
		if tpl.MaxLifetimeSeconds > 0 {
			maxLifeSec = tpl.MaxLifetimeSeconds
		}
		if tpl.IdleTimeoutSeconds > 0 {
			idleSec = tpl.IdleTimeoutSeconds
		}
	}
	if now.Sub(ref) > time.Duration(maxLifeSec)*time.Second {
		if info.running > 0 {
			return reclaimDrain, reasonMaxLifetime
		}
		return reclaimDelete, reasonMaxLifetime
	}
	if info.running > 0 {
		return reclaimNone, ""
	}
	if now.Sub(onlineSeenRef(ref, info, hasRunner)) > offlineReclaimLimit(inst, tpl, hasTpl, idleSec) {
		return reclaimDelete, reasonIdle
	}
	return fastIdleDecision(inst, tpl, hasTpl, info, hasRunner, demand, now)
}

func onlineSeenRef(bootRef time.Time, info runnerRuntimeInfo, hasRunner bool) time.Time {
	if hasRunner && info.lastSeen != nil {
		return *info.lastSeen
	}
	return bootRef
}

func offlineReclaimLimit(inst CloudInstance, tpl CloudTemplate, hasTpl bool, idleSec int) time.Duration {
	if inst.JobsExecuted > 0 {
		return max(time.Duration(idleSec)*time.Second, defaultMinOfflineGrace)
	}
	firstIdleSec := defaultFirstIdleSec
	if hasTpl && tpl.FirstIdleTimeoutSeconds > 0 {
		firstIdleSec = tpl.FirstIdleTimeoutSeconds
	}
	return max(time.Duration(firstIdleSec)*time.Second+firstIdleOfflineBuffer, minFirstIdleOfflineGrace)
}

func fastIdleDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	info runnerRuntimeInfo,
	hasRunner bool,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	if !hasTpl || tpl.FastIdleTimeoutSeconds <= 0 {
		return reclaimNone, ""
	}
	if demand != nil && hasMatchingDemand(emptyRunnerForInstance(inst, tpl, demand.runnerSpecs), demand.reqs) {
		return reclaimNone, ""
	}
	idleSince := inst.CreatedAt
	if inst.BootedAt != nil && inst.BootedAt.After(idleSince) {
		idleSince = *inst.BootedAt
	}
	if hasRunner && info.lastFinishedAt != nil && info.lastFinishedAt.After(idleSince) {
		idleSince = *info.lastFinishedAt
	}
	if now.Sub(idleSince) >= time.Duration(tpl.FastIdleTimeoutSeconds)*time.Second {
		return reclaimDrain, reasonQueueEmptyIdle
	}
	return reclaimNone, ""
}

func (p *reconcilePass) loadFastIdleDemandIfNeeded(
	ctx context.Context,
	active []CloudInstance,
	cfgMaps *providerMaps,
	rt map[int64]runnerRuntimeInfo,
) (*fastIdleDemand, error) {
	var (
		needFastIdleDemand bool
		fastIdleRunnerIDs  []int64
	)
	for _, inst := range active {
		if inst.State != InstanceOnline {
			continue
		}
		running := 0
		if inst.RunnerID != nil {
			running = rt[*inst.RunnerID].running
		}
		tpl, hasTpl := cfgMaps.tplByID[inst.TemplateID]
		if running == 0 && hasTpl && tpl.FastIdleTimeoutSeconds > 0 {
			needFastIdleDemand = true
			if inst.RunnerID != nil {
				fastIdleRunnerIDs = append(fastIdleRunnerIDs, *inst.RunnerID)
			}
		}
	}
	if !needFastIdleDemand {
		return nil, nil
	}
	return p.loadFastIdleDemand(ctx, fastIdleRunnerIDs)
}

func (p *reconcilePass) drainReclaimInstance(ctx context.Context, inst CloudInstance, reason string) (bool, error) {
	if err := p.store.DrainInstanceAndRunner(ctx, inst.ID, reason); err != nil {
		if errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) {
			p.invalidateInstances()
			return true, nil
		}
		return false, err
	}
	p.invalidateInstances()
	if reason == reasonQueueEmptyIdle {
		p.c.log.Info("云端实例空队列闲置超时，触发主动排空回收", "instance", inst.Name, "reason", reason)
	} else {
		p.c.log.Info("云端实例达到最大存活时限，先排空运行中任务", "instance", inst.Name, "reason", reason)
	}
	return true, nil
}

func (p *reconcilePass) reclaimInstances(ctx context.Context) error {
	active, err := p.listActiveInstances(ctx)
	if err != nil {
		return err
	}
	unbilled, err := p.store.ListUnbilledTerminalInstances(ctx)
	if err != nil {
		return err
	}
	unbilledDisks, err := p.store.ListUnbilledTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	nonTerminalDisks, err := p.listNonTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	orphanCreating := orphanCreatingDisks(nonTerminalDisks, active)
	if len(active) == 0 && len(unbilled) == 0 && len(unbilledDisks) == 0 && len(orphanCreating) == 0 {
		return nil
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}
	var (
		errs      []error
		notifyHub bool
	)
	if len(active) > 0 && len(nonTerminalDisks) > 0 {
		if cerr := p.confirmPendingCacheDisks(ctx, cfgMaps, active, nonTerminalDisks); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	var (
		rt     map[int64]runnerRuntimeInfo
		demand *fastIdleDemand
	)
	if len(active) > 0 {
		rt, err = p.loadRunnerRuntime(ctx, active)
		if err != nil {
			return err
		}
		demand, err = p.loadFastIdleDemandIfNeeded(ctx, active, cfgMaps, rt)
		if err != nil {
			return err
		}
	}
	now := p.c.now()
	for _, inst := range active {
		tpl, hasTpl := cfgMaps.tplByID[inst.TemplateID]
		action, reason := p.c.reclaimDecision(inst, tpl, hasTpl, rt, demand, now)
		if action == reclaimNone {
			continue
		}
		if inst.TerminationReason == reasonPreempted {
			reason = reasonPreempted
		}
		if action == reclaimDrain {
			drained, derr := p.drainReclaimInstance(ctx, inst, reason)
			if derr != nil {
				errs = append(errs, derr)
				continue
			}
			notifyHub = notifyHub || drained
			continue
		}
		changed, derr := p.deleteAndFinalizeInstance(ctx, cfgMaps, inst, reason)
		if changed {
			notifyHub = true
		}
		if derr != nil {
			errs = append(errs, derr)
		}
	}
	for i := range orphanCreating {
		if _, rerr := p.resolveCreatingDiskOnTermination(ctx, cfgMaps, &orphanCreating[i], "所属实例已终结，清理孤立创建中缓存盘"); rerr != nil {
			errs = append(errs, rerr)
		}
	}
	errs = append(errs, p.reportUnbilledResources(ctx, cfgMaps, unbilled, unbilledDisks)...)
	if notifyHub && p.c.hub != nil {
		p.c.hub.All()
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reportUnbilledResources(ctx context.Context, cfgMaps *providerMaps, unbilled []CloudInstance, unbilledDisks []CloudCacheDisk) []error {
	var errs []error
	for _, inst := range unbilled {
		if berr := p.reportInstanceUsage(ctx, cfgMaps, inst); berr != nil {
			errs = append(errs, berr)
		}
	}
	for _, disk := range unbilledDisks {
		if berr := p.reportCacheDiskUsage(ctx, cfgMaps, disk); berr != nil {
			errs = append(errs, berr)
		}
	}
	return errs
}

func (p *reconcilePass) deleteRemoteInstance(ctx context.Context, cfgMaps *providerMaps, inst *CloudInstance) (okToFinalize bool) {
	prov, ok := cfgMaps.provByID[inst.ProviderID]
	if !ok {
		p.c.log.Error("待删除云实例所属云账号不存在", "instance", inst.Name, "provider_id", inst.ProviderID)
		return false
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试删除实例", "instance", inst.Name, "provider", prov.Name, "err", err)
		_ = p.store.SetInstanceLastError(ctx, inst.ID, err.Error())
		return false
	}
	clusterTag := p.c.providerClusterTag(prov)
	if inst.Zone == "" {
		remote, found, lerr := p.lookupCreatedRemote(ctx, cloudProv, clusterTag, inst.Name)
		p.invalidateAfterCloudIO()
		if lerr != nil {
			p.c.log.Warn("反查无可用区记录的云端实例失败，将在下轮重试", "instance", inst.Name, "provider", prov.Name, "err", lerr)
			_ = p.store.SetInstanceLastError(ctx, inst.ID, lerr.Error())
			return false
		}
		if found {
			inst.Zone = remote.Zone
			inst.ProviderRef = cmp.Or(inst.ProviderRef, remote.ProviderRef)
			_ = p.store.AttachInstanceCloudRef(ctx, inst.ID, inst.Zone, inst.ProviderRef)
		}
	}
	if inst.Zone == "" && inst.ProviderRef == "" {
		return true
	}
	delErr := cloudProv.DeleteInstance(ctx, cloud.DeleteSpec{
		Name:        inst.Name,
		Zone:        inst.Zone,
		ProviderRef: inst.ProviderRef,
		ClusterTag:  clusterTag,
	})
	p.invalidateAfterCloudIO()
	if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
		p.c.log.Warn("删除云端实例失败，将在下轮重试", "instance", inst.Name, "zone", inst.Zone, "err", delErr)
		_ = p.store.SetInstanceLastError(ctx, inst.ID, delErr.Error())
		return false
	}
	return true
}

func (p *reconcilePass) deleteAndFinalizeInstance(ctx context.Context, cfgMaps *providerMaps, inst CloudInstance, reason string) (stateChanged bool, err error) {
	if inst.State != InstanceDeleting {
		if err := p.store.MarkInstanceDeleting(ctx, inst.ID, reason); err != nil {
			if errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) {
				p.invalidateInstances()
				return false, nil
			}
			return false, err
		}
		p.invalidateInstances()
		stateChanged = true
	}

	if !p.deleteRemoteInstance(ctx, cfgMaps, &inst) {
		return stateChanged, nil
	}

	ready, diskCompatible, err := p.prepareAttachedDiskForFinalize(ctx, cfgMaps, inst.ID)
	if err != nil {
		return stateChanged, err
	}
	if !ready {
		return stateChanged, nil
	}

	finalInst, err := p.store.FinalizeTerminatedInstanceWithDiskPolicy(ctx, inst.ID, reason, p.c.now(), diskCompatible)
	if err != nil {
		return stateChanged, err
	}
	p.invalidateInstances()
	p.invalidateDisks()
	stateChanged = true
	if finalInst.TerminationReason == reasonPreempted && finalInst.Zone != "" {
		if zerr := p.store.RecordZonePreempt(ctx, finalInst.ProviderID, finalInst.TemplateID, finalInst.Zone, p.c.now()); zerr != nil {
			p.c.log.Warn("记录可用区抢占健康度失败", "provider_id", finalInst.ProviderID, "template_id", finalInst.TemplateID, "zone", finalInst.Zone, "err", zerr)
		}
	}
	p.c.log.Info("已回收并销毁云端实例", "instance", finalInst.Name, "reason", finalInst.TerminationReason, "jobs_executed", finalInst.JobsExecuted)
	return stateChanged, p.reportInstanceUsage(ctx, cfgMaps, *finalInst)
}

func (p *reconcilePass) prepareAttachedDiskForFinalize(ctx context.Context, cfgMaps *providerMaps, instID int64) (ready, compatible bool, err error) {
	attachedDisk, err := p.store.GetCacheDiskByInstance(ctx, instID)
	if errors.Is(err, ErrNotFound) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if attachedDisk.State == CacheDiskCreating {
		resolved, rerr := p.resolveCreatingDiskOnTermination(ctx, cfgMaps, attachedDisk, "实例终止时缓存盘未完成挂载确认")
		return resolved, false, rerr
	}
	return true, p.c.cacheDiskMatchesPool(*attachedDisk, cfgMaps), nil
}

func (p *reconcilePass) resolveCreatingDiskOnTermination(ctx context.Context, cfgMaps *providerMaps, disk *CloudCacheDisk, reason string) (bool, error) {
	prov, ok := cfgMaps.provByID[disk.ProviderID]
	if !ok {
		p.c.log.Error("创建中孤立缓存盘所属云账号不存在", "disk", disk.Name, "provider_id", disk.ProviderID)
		return false, nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试核实创建中缓存盘", "disk", disk.Name, "provider", prov.Name, "err", err)
		return false, nil
	}
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		if ferr := p.store.MarkCacheDiskFailed(ctx, disk.ID, reason, p.c.now()); ferr != nil && !errors.Is(ferr, ErrInvalidTransition) && !errors.Is(ferr, ErrNotFound) {
			return false, ferr
		}
		p.invalidateDisks()
		return true, nil
	}
	remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, p.c.providerClusterTag(prov), disk.Name)
	p.invalidateAfterCloudIO()
	if lerr != nil {
		p.c.log.Warn("反查创建中孤立缓存盘失败，将在下轮重试", "disk", disk.Name, "provider", prov.Name, "err", lerr)
		return false, nil
	}
	if found {
		if derr := p.store.DetachCacheDiskForDeleting(ctx, disk.ID, remote.Zone, remote.ProviderRef, reason); derr != nil && !errors.Is(derr, ErrInvalidTransition) && !errors.Is(derr, ErrNotFound) {
			return false, derr
		}
		p.invalidateDisks()
		p.c.log.Warn("发现创建中孤立缓存盘已存在于云端，已转入待销毁", "disk", disk.Name, "provider", prov.Name, "zone", remote.Zone)
		return true, nil
	}
	if ferr := p.store.MarkCacheDiskFailed(ctx, disk.ID, reason, p.c.now()); ferr != nil && !errors.Is(ferr, ErrInvalidTransition) && !errors.Is(ferr, ErrNotFound) {
		return false, ferr
	}
	p.invalidateDisks()
	return true, nil
}

func (p *reconcilePass) reportInstanceUsage(ctx context.Context, cfgMaps *providerMaps, inst CloudInstance) error {
	provKind, provName := "unknown", "unknown"
	if prov, ok := cfgMaps.provByID[inst.ProviderID]; ok {
		provKind, provName = prov.Kind, prov.Name
	}
	tplName := "unknown"
	if t, ok := cfgMaps.tplByID[inst.TemplateID]; ok {
		tplName = t.Name
	}
	var runtimeSec int64
	if inst.State != InstanceFailed || inst.BootedAt != nil {
		end := p.c.now()
		if inst.TerminatedAt != nil {
			end = *inst.TerminatedAt
		}
		runtimeSec = max(int64(end.Sub(inst.CreatedAt).Seconds()), int64(0))
	}
	var execSec int64
	if inst.RunnerID != nil {
		if err := p.conn.QueryRow(ctx, `SELECT coalesce(sum(greatest(extract(epoch FROM (coalesce(finished_at, now()) - started_at)), 0)), 0)::bigint
			FROM attempts WHERE runner_id=$1`, *inst.RunnerID).Scan(&execSec); err != nil {
			return err
		}
	}
	_, err := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:     inst.ID,
		ProviderKind:   provKind,
		ProviderName:   provName,
		TemplateName:   tplName,
		Failed:         inst.State == InstanceFailed || inst.TerminationReason == reasonBootTimeout,
		Preempted:      inst.TerminationReason == reasonPreempted,
		JobsExecuted:   inst.JobsExecuted,
		RuntimeSeconds: runtimeSec,
		ExecSeconds:    execSec,
	})
	return err
}
