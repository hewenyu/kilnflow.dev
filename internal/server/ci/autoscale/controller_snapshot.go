package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func (p *reconcilePass) buildPlanInput(ctx context.Context, cfgMaps *providerMaps, jobs []*cistore.Job) (PlanInput, error) {
	now := p.c.now()
	active, err := p.listActiveInstances(ctx)
	if err != nil {
		return PlanInput{}, err
	}
	provActive := map[int64]int{}
	tplActive := map[int64]int{}
	var inFlight []InstanceSnapshot
	for _, inst := range active {
		provActive[inst.ProviderID]++
		tplActive[inst.TemplateID]++
		if inst.State == InstanceCreating || inst.State == InstanceBooting {
			inFlight = append(inFlight, InstanceSnapshot{
				ID:          inst.ID,
				ProviderID:  inst.ProviderID,
				TemplateID:  inst.TemplateID,
				State:       inst.State,
				CreatedAt:   inst.CreatedAt,
				HasWarmDisk: inst.CacheDiskID != nil,
			})
		}
	}

	providers := make([]ProviderSnapshot, 0, len(cfgMaps.providers))
	for _, prov := range cfgMaps.providers {
		providers = append(providers, ProviderSnapshot{
			ID:              prov.ID,
			Name:            prov.Name,
			Kind:            prov.Kind,
			Enabled:         prov.Enabled,
			MaxInstances:    prov.MaxInstances,
			ActiveInstances: provActive[prov.ID],
		})
	}
	tplIDs := make([]int64, 0, len(cfgMaps.templates))
	for _, t := range cfgMaps.templates {
		tplIDs = append(tplIDs, t.ID)
	}
	bootMedians, err := queryTemplateBootMedians(ctx, p.conn, tplIDs)
	if err != nil {
		return PlanInput{}, err
	}
	zoneHealth, err := p.store.ListZoneHealthByTemplates(ctx, tplIDs)
	if err != nil {
		return PlanInput{}, err
	}
	idleDisks, err := p.listIdleCacheDisks(ctx, now)
	if err != nil {
		return PlanInput{}, err
	}
	warmDisks := toWarmCacheDiskSnapshots(idleDisks)

	templates := make([]TemplateSnapshot, 0, len(cfgMaps.templates))
	tplSpecs := make([]string, 0, len(cfgMaps.templates))
	seenSpec := make(map[string]struct{}, len(cfgMaps.templates))
	for _, t := range cfgMaps.templates {
		estBoot := bootMedians[t.ID]
		if estBoot <= 0 {
			estBoot = defaultEstimatedBoot
		}
		provKind := ""
		if prov, ok := cfgMaps.provByID[t.ProviderID]; ok {
			provKind = prov.Kind
		}
		cacheCfg := p.c.parseTemplateCacheConfig(provKind, t.ProviderConfig)
		machineSpec := parseTemplateMachineSpec(t.ProviderConfig, t.Name)
		if machineSpec != "" {
			if _, ok := seenSpec[machineSpec]; !ok {
				seenSpec[machineSpec] = struct{}{}
				tplSpecs = append(tplSpecs, machineSpec)
			}
		}
		templates = append(templates, TemplateSnapshot{
			ID:                        t.ID,
			ProviderID:                t.ProviderID,
			Name:                      t.Name,
			Pool:                      t.Pool,
			ScaleMode:                 t.ScaleMode,
			Platforms:                 t.Platforms,
			Executors:                 t.Executors,
			CPU:                       t.CPU,
			MemoryBytes:               t.MemoryBytes,
			Spot:                      t.Spot,
			HourlyCostUSD:             t.HourlyCostUSD,
			OSLicensePerVCPUHourlyUSD: t.OSLicensePerVCPUHourlyUSD,
			DiskGBMonthlyUSD:          t.DiskGBMonthlyUSD,
			EphemeralIPHourlyUSD:      t.EphemeralIPHourlyUSD,
			BootDiskSizeGB:            parseTemplateBootDiskSizeGB(t.ProviderConfig),
			MinBillingSeconds:         t.MinBillingSeconds,
			Priority:                  t.Priority,
			MaxInstances:              t.MaxInstances,
			ActiveInstances:           tplActive[t.ID],
			QueueGrace:                time.Duration(t.QueueGraceSeconds) * time.Second,
			EstimatedBoot:             estBoot,
			CooldownUntil:             t.CooldownUntil,
			MachineSpec:               machineSpec,
			CacheDiskEnabled:          t.CacheDiskEnabled,
			CacheDiskSizeGB:           t.CacheDiskSizeGB,
			CacheDiskType:             cacheCfg.DiskType,
			ArchKey:                   templateArchKey(t.Platforms),
			Zones:                     cacheCfg.Zones,
			FastIdleTimeout:           time.Duration(max(t.FastIdleTimeoutSeconds, 0)) * time.Second,
		})
	}
	spotRates := computeTemplateSpotPreemptRates(templates, zoneHealth, now)
	for i := range templates {
		templates[i].SpotPreemptRate = spotRates[templates[i].ID]
	}

	runners, err := p.loadRunnerSnapshots(ctx, cfgMaps.tplByID, now)
	if err != nil {
		return PlanInput{}, err
	}
	pending, pendingKeys, repoRunning, repoMax, matrixRunning, matrixMax, err := p.loadJobQuotaSnapshots(ctx, jobs)
	if err != nil {
		return PlanInput{}, err
	}
	allKeys := collectPendingDurationKeys(pendingKeys)
	durEst, err := queryJobDurationProfiles(ctx, p.conn, allKeys)
	if err != nil {
		return PlanInput{}, err
	}
	for i := range pending {
		if k, ok := pendingKeys[pending[i].ID]; ok {
			pending[i].EstimatedDurationBySpec = durEst.specMapForJob(k, tplSpecs)
			if d := durEst.byJob[k]; d > 0 {
				pending[i].EstimatedDuration = d
			}
			if d := durEst.byRepoPlatform[repoPlatformKey{repoID: k.repoID, platform: k.platform}]; d > 0 {
				pending[i].RepoPlatformDuration = d
			}
		}
	}

	return PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: p.c.cfg.GlobalMaxInstances,
		Now:                now,
		Providers:          providers,
		Templates:          templates,
		InFlightInstances:  inFlight,
		Runners:            runners,
		PendingJobs:        pending,
		WarmCacheDisks:     warmDisks,
		RepoRunning:        repoRunning,
		RepoMaxConcurrency: repoMax,
		MatrixRunning:      matrixRunning,
		MatrixMaxParallel:  matrixMax,
	}, nil
}

func toWarmCacheDiskSnapshots(disks []CloudCacheDisk) []WarmCacheDiskSnapshot {
	if len(disks) == 0 {
		return nil
	}
	out := make([]WarmCacheDiskSnapshot, 0, len(disks))
	for _, d := range disks {
		var repoID int64
		if d.LastRepoID != nil {
			repoID = *d.LastRepoID
		}
		out = append(out, WarmCacheDiskSnapshot{
			ProviderID: d.ProviderID,
			ArchKey:    strings.TrimSpace(d.ArchKey),
			DiskType:   strings.TrimSpace(d.DiskType),
			SizeGB:     d.SizeGB,
			Zone:       strings.TrimSpace(d.Zone),
			LastRepoID: repoID,
		})
	}
	return out
}

func computeTemplateSpotPreemptRates(templates []TemplateSnapshot, health []ZoneHealth, now time.Time) map[int64]float64 {
	rates := make(map[int64]float64, len(templates))
	if len(health) == 0 {
		return rates
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-zoneHealthWindow)
	zonesByTpl := make(map[int64][]string, len(templates))
	spotTpl := make(map[int64]bool, len(templates))
	for _, t := range templates {
		if t.Spot {
			spotTpl[t.ID] = true
			zonesByTpl[t.ID] = t.Zones
		}
	}
	type totals struct{ preempts, successes int }
	agg := make(map[int64]totals, len(spotTpl))
	for _, h := range health {
		if !spotTpl[h.TemplateID] {
			continue
		}
		if zs := zonesByTpl[h.TemplateID]; len(zs) > 0 && !slices.Contains(zs, h.Zone) {
			continue
		}
		cur := agg[h.TemplateID]
		if h.PreemptCount > 0 && h.LastPreemptAt != nil && !h.LastPreemptAt.Before(cutoff) {
			cur.preempts += h.PreemptCount
		}
		if h.SuccessCount > 0 && h.LastSuccessAt != nil && !h.LastSuccessAt.Before(cutoff) {
			cur.successes += h.SuccessCount
		}
		agg[h.TemplateID] = cur
	}
	for tplID, t := range agg {
		if t.preempts <= 0 {
			continue
		}
		denom := float64(t.preempts + max(t.successes, 1))
		rates[tplID] = min(float64(t.preempts)/denom, maxSpotPreemptRate)
	}
	return rates
}

func (p *reconcilePass) loadRunnerSnapshots(ctx context.Context, tplByID map[int64]CloudTemplate, now time.Time) ([]RunnerSnapshot, error) {
	rows, err := p.conn.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.ephemeral, c.spot, c.platforms, c.executors,
		c.capacity, c.capabilities, r.last_seen_at, ci.template_id, ci.created_at,
		coalesce(ci.state IN ('draining','deleting','terminated','failed'), false)
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
		WHERE r.state='active' AND c.archived_at IS NULL
		ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	var list []RunnerSnapshot
	byID := map[int64]int{}
	onlineCutoff := now.Add(-store.RunnerOnlineWindow)
	for rows.Next() {
		var (
			snap         RunnerSnapshot
			capRaw       []byte
			capsRaw      []byte
			lastSeen     *time.Time
			tplID        *int64
			ciCreatedAt  *time.Time
			ciTerminated bool
		)
		if err := rows.Scan(&snap.ID, &snap.Name, &snap.Pool, &snap.Drain, &snap.Ephemeral, &snap.Spot,
			&snap.Platforms, &snap.Executors, &capRaw, &capsRaw, &lastSeen, &tplID, &ciCreatedAt, &ciTerminated); err != nil {
			rows.Close()
			return nil, err
		}
		snap.Online = lastSeen != nil && lastSeen.After(onlineCutoff)
		snap.Drain = snap.Drain || ciTerminated
		if tplID != nil {
			snap.TemplateID = *tplID
			if tpl, ok := tplByID[*tplID]; ok {
				snap.MachineSpec = parseTemplateMachineSpec(tpl.ProviderConfig, tpl.Name)
			}
		}
		if ciCreatedAt != nil {
			snap.CreatedAt = *ciCreatedAt
		}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				snap.Cap = &rc
			}
		}
		if snap.Cap == nil && tplID != nil {
			if tpl, ok := tplByID[*tplID]; ok {
				snap.Cap = templateCapacity(tpl.CPU, tpl.MemoryBytes)
			}
		}
		if snap.Cap == nil {
			snap.LegacyFree = scheduler.LegacyFree(capsRaw)
		}
		byID[snap.ID] = len(list)
		list = append(list, snap)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return list, nil
	}

	lrows, err := p.conn.Query(ctx, `SELECT a.runner_id, count(*)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
		WHERE j.state='running' AND a.runner_id IS NOT NULL
		GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var (
			runnerID int64
			n        int
		)
		if err := lrows.Scan(&runnerID, &n); err != nil {
			return nil, err
		}
		idx, ok := byID[runnerID]
		if !ok {
			continue
		}
		list[idx].Running += n
	}
	return list, lrows.Err()
}

func (p *reconcilePass) loadJobQuotaSnapshots(ctx context.Context, jobs []*cistore.Job) (
	pending []PendingJob,
	pendingKeys map[int64]jobDurationKey,
	repoRunning map[int64]int,
	repoMax map[int64]int,
	matrixRunning map[MatrixKey]int,
	matrixMax map[MatrixKey]int,
	err error,
) {
	runIDs := make([]int64, 0, len(jobs))
	seenRun := make(map[int64]struct{}, len(jobs))
	var parallelRuns []int64
	seenParallel := map[int64]struct{}{}
	for _, j := range jobs {
		if _, ok := seenRun[j.RunID]; !ok {
			seenRun[j.RunID] = struct{}{}
			runIDs = append(runIDs, j.RunID)
		}
		if j.Spec.MaxParallel > 0 {
			if _, ok := seenParallel[j.RunID]; !ok {
				seenParallel[j.RunID] = struct{}{}
				parallelRuns = append(parallelRuns, j.RunID)
			}
		}
	}

	type runInfo struct {
		repoID   int64
		workflow string
	}
	runMeta := make(map[int64]runInfo, len(runIDs))
	rows, err := p.conn.Query(ctx, `SELECT id, repo_id, workflow FROM runs WHERE id=ANY($1)`, runIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for rows.Next() {
		var runID int64
		var info runInfo
		if err := rows.Scan(&runID, &info.repoID, &info.workflow); err != nil {
			rows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		runMeta[runID] = info
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	repoIDs := make([]int64, 0, len(runMeta))
	seenRepo := make(map[int64]struct{}, len(runMeta))
	for _, info := range runMeta {
		if _, ok := seenRepo[info.repoID]; !ok {
			seenRepo[info.repoID] = struct{}{}
			repoIDs = append(repoIDs, info.repoID)
		}
	}

	repoMax = make(map[int64]int, len(repoIDs))
	mrows, err := p.conn.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id=ANY($1)`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for mrows.Next() {
		var rid int64
		var mc int
		if err := mrows.Scan(&rid, &mc); err != nil {
			mrows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		repoMax[rid] = mc
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	repoRunning = make(map[int64]int, len(repoIDs))
	rrows, err := p.conn.Query(ctx, `SELECT r.repo_id, count(*) FROM jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.state='running' AND r.repo_id=ANY($1) GROUP BY 1`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for rrows.Next() {
		var rid int64
		var n int
		if err := rrows.Scan(&rid, &n); err != nil {
			rrows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		repoRunning[rid] = n
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	matrixRunning = map[MatrixKey]int{}
	matrixMax = map[MatrixKey]int{}
	if len(parallelRuns) > 0 {
		prows, err := p.conn.Query(ctx, `SELECT run_id, rerun, job_name, count(*) FROM jobs
			WHERE state='running' AND run_id=ANY($1) GROUP BY 1, 2, 3`, parallelRuns)
		if err != nil {
			return nil, nil, nil, nil, nil, nil, err
		}
		for prows.Next() {
			var runID int64
			var rerun, n int
			var jobName string
			if err := prows.Scan(&runID, &rerun, &jobName, &n); err != nil {
				prows.Close()
				return nil, nil, nil, nil, nil, nil, err
			}
			matrixRunning[MatrixKey{RunID: runID, Group: matrixGroupKey(rerun, jobName)}] = n
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return nil, nil, nil, nil, nil, nil, err
		}
	}

	preemptedCount, err := p.loadJobPreemptedCounts(ctx, jobs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	hasDownstream, err := p.loadJobsHasDownstream(ctx, jobs, runIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	pending = make([]PendingJob, 0, len(jobs))
	pendingKeys = make(map[int64]jobDurationKey, len(jobs))
	for _, j := range jobs {
		queuedAt := j.CreatedAt
		if j.QueuedAt != nil {
			queuedAt = *j.QueuedAt
		}
		group := ""
		if j.Spec.MaxParallel > 0 {
			group = matrixGroupKey(j.Rerun, j.JobName)
			matrixMax[MatrixKey{RunID: j.RunID, Group: group}] = j.Spec.MaxParallel
		}
		meta := runMeta[j.RunID]
		pendingKeys[j.ID] = jobDurationKey{
			repoID:   meta.repoID,
			workflow: meta.workflow,
			jobName:  j.JobName,
			platform: j.Platform,
		}
		pending = append(pending, PendingJob{
			ID:             j.ID,
			RepoID:         meta.repoID,
			RunID:          j.RunID,
			MatrixGroup:    group,
			Priority:       j.Priority,
			HasDownstream:  hasDownstream[j.ID],
			PreemptedCount: preemptedCount[j.ID],
			CreatedAt:      j.CreatedAt,
			QueuedAt:       queuedAt,
			Req:            scheduler.RequirementsOf(j),
		})
	}
	return pending, pendingKeys, repoRunning, repoMax, matrixRunning, matrixMax, nil
}

const queryJobsHasDownstreamSQL = `SELECT DISTINCT dep_id
	FROM jobs w
	JOIN runs r ON r.id = w.run_id
	CROSS JOIN LATERAL unnest(w.needs) AS dep_id
	WHERE w.run_id = ANY($1)
	  AND w.rerun = r.current_rerun
	  AND r.state = 'active'
	  AND w.state = 'waiting'
	  AND dep_id = ANY($2)`

func (p *reconcilePass) loadJobsHasDownstream(ctx context.Context, jobs []*cistore.Job, runIDs []int64) (map[int64]bool, error) {
	if len(jobs) == 0 || len(runIDs) == 0 {
		return map[int64]bool{}, nil
	}
	jobIDs := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		jobIDs = append(jobIDs, j.ID)
	}
	return queryJobsHasDownstream(ctx, p.conn, runIDs, jobIDs)
}

func queryJobsHasDownstream(ctx context.Context, q store.Querier, runIDs, jobIDs []int64) (map[int64]bool, error) {
	result := make(map[int64]bool, len(jobIDs))
	if len(jobIDs) == 0 || len(runIDs) == 0 {
		return result, nil
	}
	rows, err := q.Query(ctx, queryJobsHasDownstreamSQL, runIDs, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var depID int64
		if err := rows.Scan(&depID); err != nil {
			return nil, err
		}
		result[depID] = true
	}
	return result, rows.Err()
}

func (p *reconcilePass) loadJobPreemptedCounts(ctx context.Context, jobs []*cistore.Job) (map[int64]int, error) {
	counts := make(map[int64]int, len(jobs))
	if len(jobs) == 0 {
		return counts, nil
	}
	jobIDs := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		jobIDs = append(jobIDs, j.ID)
	}
	rows, err := p.conn.Query(ctx, `SELECT job_id, count(*)
		FROM attempts
		WHERE job_id=ANY($1) AND error_class='infra.preempted'
		GROUP BY job_id`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var jobID int64
		var n int
		if err := rows.Scan(&jobID, &n); err != nil {
			return nil, err
		}
		counts[jobID] = n
	}
	return counts, rows.Err()
}

func matrixGroupKey(rerun int, jobName string) string {
	return fmt.Sprintf("%d:%s", rerun, jobName)
}
