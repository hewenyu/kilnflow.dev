package autoscale

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
)

// Plan 根据当前队列、在线 Runner、在途实例、热盘、Spot 健康度、并发配额与模板策略，计算本次扩容计划。
func Plan(in PlanInput) PlanOutput {
	out := PlanOutput{JobReasons: map[int64]string{}}
	jobs := sortPendingJobs(in.PendingJobs)
	if !in.GlobalEnabled {
		for _, j := range jobs {
			out.JobReasons[j.ID] = "全局弹性扩容已关闭"
		}
		return out
	}
	if len(jobs) == 0 {
		return out
	}

	tplByID := make(map[int64]TemplateSnapshot, len(in.Templates))
	for _, t := range in.Templates {
		tplByID[t.ID] = t
	}
	state := newPlanState(in)
	onlineFleet, emptyPermanents := buildOnlineFleet(in.Runners, tplByID)
	placedByRunner := map[int64]*onlinePlacement{}

	var unmet []unmetJob
	for _, j := range jobs {
		if why := blockedByConcurrency(j, state.repoRunning, state.repoMax, state.matrixRunning, state.matrixMax); why != "" {
			out.JobReasons[j.ID] = why
			continue
		}
		if node := placeInVirtualFleet(onlineFleet, j.Req); node != nil {
			recordConcurrency(j, state.repoRunning, state.matrixRunning)
			pl := placedByRunner[node.runner.ID]
			if pl == nil {
				pl = &onlinePlacement{}
				placedByRunner[node.runner.ID] = pl
			}
			pl.placed++
			if dur := j.estimateDurationFor(node.machineSpec); dur > pl.maxDuration {
				pl.maxDuration = dur
			}
			if j.RunID > 0 {
				if pl.runIDs == nil {
					pl.runIDs = map[int64]bool{}
				}
				pl.runIDs[j.RunID] = true
			}
			continue
		}
		gap := gapOverflow
		if !canAnyPermanentFitEmpty(emptyPermanents, j.Req) {
			gap = gapMissing
		}
		unmet = append(unmet, unmetJob{job: j, gap: gap})
	}
	if len(unmet) == 0 {
		return out
	}

	starvationThreshold := computeStarvationThreshold(in.Templates, state.profile)
	sortUnmetBase(unmet, in.Now, starvationThreshold)
	timelinePool := buildTimelinePool(in.Runners, in.RunningJobs, placedByRunner, in.InFlightInstances, tplByID, in.Now)

	covered := make([]bool, len(unmet))
	actionIdx := map[actionKey]int{}
	nextPlannedKey := int64(1_000_000)

	for {
		idx := pickNextUnmet(unmet, covered, in.Templates, in.Now, starvationThreshold, state)
		if idx < 0 {
			break
		}
		u := unmet[idx]
		if why := blockedByConcurrency(u.job, state.repoRunning, state.repoMax, state.matrixRunning, state.matrixMax); why != "" {
			out.JobReasons[u.job.ID] = why
			covered[idx] = true
			continue
		}

		avoidSpot := u.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(u, in.Templates, in.Now, state)
		if placeInFlightFirstWave(timelinePool, u.job, avoidSpot) {
			recordConcurrency(u.job, state.repoRunning, state.matrixRunning)
			covered[idx] = true
			continue
		}

		compat := compatibleTimelineRunners(timelinePool, u.job.Req, avoidSpot)
		best, ok, stage, reason := pickBestTemplate(u, idx, unmet, covered, in.Templates, in.Now, state)

		if len(compat) == 0 {
			if !ok {
				out.JobReasons[u.job.ID] = reason
				if stage != stageGraceWait {
					out.UncoveredJobs++
				}
				covered[idx] = true
				continue
			}
			launchCandidate(best, DecisionCoverage,
				fmt.Sprintf("无兼容机器覆盖需求（%s，估算成本 $%.4f）", best.tpl.Name, best.launchCost),
				0, 0,
				unmet, covered, state, &timelinePool, &nextPlannedKey, &out, actionIdx)
			continue
		}

		if !ok {
			assignSerialOnTimeline(compat, u.job)
			if stage == stageGraceWait {
				out.JobReasons[u.job.ID] = reason
			} else {
				out.SerialReuseCount++
				out.SerialReuseJobIDs = append(out.SerialReuseJobIDs, u.job.ID)
				out.JobReasons[u.job.ID] = reason + "，排入已有兼容机串行复用"
			}
			covered[idx] = true
			continue
		}

		eval := evaluateParallelVsSerial(u, idx, best, unmet, covered, timelinePool, compat, avoidSpot, in.Now, state)
		if !eval.allow {
			assignSerialOnTimeline(compat, u.job)
			out.SerialReuseCount++
			out.SerialReuseJobIDs = append(out.SerialReuseJobIDs, u.job.ID)
			out.JobReasons[u.job.ID] = eval.reason
			covered[idx] = true
			continue
		}

		launchCandidate(best, DecisionParallel, eval.reason, eval.deltaCostUSD, eval.batchSaved.Seconds(),
			unmet, covered, state, &timelinePool, &nextPlannedKey, &out, actionIdx)
	}

	var maxMakespan time.Duration
	for _, tr := range timelinePool {
		if tr.availableAt > maxMakespan {
			maxMakespan = tr.availableAt
		}
	}
	out.EstimatedMakespanSeconds = maxMakespan.Seconds()
	return out
}

func launchCandidate(
	cand candidatePlan,
	kind string,
	decisionReason string,
	incrementalCostUSD float64,
	savedSeconds float64,
	unmet []unmetJob,
	covered []bool,
	state *planState,
	timelinePool *[]*timelineRunner,
	nextPlannedKey *int64,
	out *PlanOutput,
	actionIdx map[actionKey]int,
) {
	state.globalUsed++
	state.provUsed[cand.tpl.ProviderID]++
	state.tplUsed[cand.tpl.ID]++
	if cand.hasWarmDisk {
		state.consumeWarmDisk(cand.tpl, unmet[cand.indices[0]].job.RepoID)
	}

	runIDs := map[int64]bool{}
	for _, i := range cand.indices {
		covered[i] = true
		recordConcurrency(unmet[i].job, state.repoRunning, state.matrixRunning)
		if rid := unmet[i].job.RunID; rid > 0 {
			runIDs[rid] = true
		}
	}

	spec := cand.tpl.costSpec()
	totalFinish := cand.bootDuration + cand.waveDuration
	baseRuntimeSec := int64(math.Ceil((totalFinish + cand.tpl.FastIdleTimeout).Seconds()))
	*timelinePool = append(*timelinePool, &timelineRunner{
		key:             *nextPlannedKey,
		kind:            timelinePlanned,
		emptyRunner:     templateRunner(cand.tpl),
		availableAt:     totalFinish,
		bootDuration:    cand.bootDuration,
		machineSpec:     cand.tpl.effectiveMachineSpec(),
		costSpec:        &spec,
		baseRuntimeSec:  baseRuntimeSec,
		fastIdle:        cand.tpl.FastIdleTimeout,
		spotPreemptRate: cand.tpl.effectiveSpotPreemptRate(),
		runIDs:          runIDs,
	})
	*nextPlannedKey++

	parallelCnt := 0
	if kind == DecisionParallel {
		parallelCnt = 1
		out.ParallelLaunchCount++
		out.TotalIncrementalCostUSD += incrementalCostUSD
		out.TotalSavedSeconds += savedSeconds
	}
	mergeAction(&out.Actions, actionIdx, ScaleAction{
		ProviderID:         cand.tpl.ProviderID,
		TemplateID:         cand.tpl.ID,
		Count:              1,
		TriggerReason:      cand.trigger,
		JobIDs:             cand.jobIDs,
		DecisionKind:       kind,
		DecisionReason:     decisionReason,
		ParallelCount:      parallelCnt,
		IncrementalCostUSD: incrementalCostUSD,
		SavedSeconds:       savedSeconds,
	})
}

func newPlanState(in PlanInput) *planState {
	s := &planState{
		profile:          in.Policy.Profile(),
		globalMax:        in.GlobalMaxInstances,
		provByID:         make(map[int64]ProviderSnapshot, len(in.Providers)),
		provUsed:         make(map[int64]int, len(in.Providers)),
		tplUsed:          make(map[int64]int, len(in.Templates)),
		repoRunning:      maps.Clone(in.RepoRunning),
		repoMax:          in.RepoMaxConcurrency,
		matrixRunning:    maps.Clone(in.MatrixRunning),
		matrixMax:        in.MatrixMaxParallel,
		warmDisks:        slices.Clone(in.WarmCacheDisks),
		warmDiskUsed:     make([]bool, len(in.WarmCacheDisks)),
		tplWarmRemaining: make(map[int64]int, len(in.Templates)),
	}
	if s.repoRunning == nil {
		s.repoRunning = map[int64]int{}
	}
	if s.matrixRunning == nil {
		s.matrixRunning = map[MatrixKey]int{}
	}
	inFlightByProv := map[int64]int{}
	inFlightByTpl := map[int64]int{}
	for _, inst := range in.InFlightInstances {
		if inst.State != "" && inst.State != InstanceCreating && inst.State != InstanceBooting {
			continue
		}
		inFlightByProv[inst.ProviderID]++
		inFlightByTpl[inst.TemplateID]++
	}
	for _, p := range in.Providers {
		s.provByID[p.ID] = p
		used := max(p.ActiveInstances, inFlightByProv[p.ID])
		s.provUsed[p.ID] = used
		s.globalUsed += used
	}
	for _, t := range in.Templates {
		s.tplUsed[t.ID] = max(t.ActiveInstances, inFlightByTpl[t.ID])
		if t.WarmCacheDisks > 0 {
			s.tplWarmRemaining[t.ID] = t.WarmCacheDisks
		}
	}
	return s
}

func (s *planState) findWarmDiskIndex(t TemplateSnapshot, preferRepoID int64) int {
	if !t.CacheDiskEnabled {
		return -1
	}
	archKey := t.effectiveArchKey()
	bestIdx := -1
	for i, d := range s.warmDisks {
		if s.warmDiskUsed[i] {
			continue
		}
		if d.ProviderID != t.ProviderID || d.SizeGB != t.CacheDiskSizeGB {
			continue
		}
		if archKey != "" && d.ArchKey != "" && d.ArchKey != archKey {
			continue
		}
		if t.CacheDiskType != "" && d.DiskType != "" && d.DiskType != t.CacheDiskType {
			continue
		}
		if len(t.Zones) > 0 && d.Zone != "" && !slices.Contains(t.Zones, d.Zone) {
			continue
		}
		if preferRepoID > 0 && d.LastRepoID == preferRepoID {
			return i
		}
		if bestIdx < 0 {
			bestIdx = i
		}
	}
	return bestIdx
}

func (s *planState) hasWarmDisk(t TemplateSnapshot, preferRepoID int64) bool {
	if !t.CacheDiskEnabled {
		return false
	}
	if len(s.warmDisks) > 0 {
		return s.findWarmDiskIndex(t, preferRepoID) >= 0
	}
	return s.tplWarmRemaining[t.ID] > 0
}

func (s *planState) consumeWarmDisk(t TemplateSnapshot, preferRepoID int64) {
	if !t.CacheDiskEnabled {
		return
	}
	if len(s.warmDisks) > 0 {
		if idx := s.findWarmDiskIndex(t, preferRepoID); idx >= 0 {
			s.warmDiskUsed[idx] = true
		}
		return
	}
	if s.tplWarmRemaining[t.ID] > 0 {
		s.tplWarmRemaining[t.ID]--
	}
}

func computeStarvationThreshold(templates []TemplateSnapshot, profile ScalePolicyProfile) time.Duration {
	var maxGrace time.Duration
	for _, t := range templates {
		if g := effectiveQueueGrace(t, profile); g > maxGrace {
			maxGrace = g
		}
	}
	return max(2*maxGrace, minStarvationThreshold)
}

func queueWaitAge(j PendingJob, now time.Time) time.Duration {
	if now.IsZero() {
		return 0
	}
	q := j.QueuedAt
	if q.IsZero() {
		q = j.CreatedAt
	}
	if q.IsZero() {
		return 0
	}
	return max(now.Sub(q), 0)
}

func effectiveCreatedAt(j PendingJob) time.Time {
	if !j.CreatedAt.IsZero() {
		return j.CreatedAt
	}
	return j.QueuedAt
}

func compareJobTimeAndID(a, b PendingJob) int {
	ca, cb := effectiveCreatedAt(a), effectiveCreatedAt(b)
	if !ca.Equal(cb) {
		if ca.Before(cb) {
			return -1
		}
		return 1
	}
	if !a.QueuedAt.Equal(b.QueuedAt) {
		if a.QueuedAt.Before(b.QueuedAt) {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.ID, b.ID)
}

func sortPendingJobs(in []PendingJob) []PendingJob {
	jobs := slices.Clone(in)
	slices.SortFunc(jobs, func(a, b PendingJob) int {
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		return compareJobTimeAndID(a, b)
	})
	return jobs
}

func sortUnmetBase(unmet []unmetJob, now time.Time, starvationThreshold time.Duration) {
	slices.SortFunc(unmet, func(a, b unmetJob) int {
		if c := cmp.Compare(b.job.Priority, a.job.Priority); c != 0 {
			return c
		}
		sa := queueWaitAge(a.job, now) >= starvationThreshold
		sb := queueWaitAge(b.job, now) >= starvationThreshold
		if sa != sb {
			if sa {
				return -1
			}
			return 1
		}
		if sa {
			return compareJobTimeAndID(a.job, b.job)
		}
		if a.gap != b.gap {
			if a.gap == gapMissing {
				return -1
			}
			return 1
		}
		if math.Abs(a.job.Req.Resources.CPU-b.job.Req.Resources.CPU) > cpuEpsilon {
			if a.job.Req.Resources.CPU > b.job.Req.Resources.CPU {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.job.Req.Resources.Memory, a.job.Req.Resources.Memory); c != 0 {
			return c
		}
		return compareJobTimeAndID(a.job, b.job)
	})
}

func availableTemplateCount(u unmetJob, templates []TemplateSnapshot, now time.Time, state *planState) int {
	avoidSpot := u.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(u, templates, now, state)
	count := 0
	for _, t := range templates {
		if avoidSpot && t.Spot {
			continue
		}
		if _, why := evaluateTemplate(t, u, now, state); why == "" {
			count++
		}
	}
	return count
}

func pickNextUnmet(unmet []unmetJob, covered []bool, templates []TemplateSnapshot, now time.Time, starvationThreshold time.Duration, state *planState) int {
	bestIdx := -1
	bestAvail := 0
	bestStarved := false
	for i, u := range unmet {
		if covered[i] {
			continue
		}
		starved := queueWaitAge(u.job, now) >= starvationThreshold
		avail := availableTemplateCount(u, templates, now, state)
		if bestIdx < 0 {
			bestIdx, bestAvail, bestStarved = i, avail, starved
			continue
		}
		if unmetMoreUrgent(u, starved, avail, unmet[bestIdx], bestStarved, bestAvail) {
			bestIdx, bestAvail, bestStarved = i, avail, starved
		}
	}
	return bestIdx
}

func unmetMoreUrgent(a unmetJob, aStarved bool, aAvail int, b unmetJob, bStarved bool, bAvail int) bool {
	if a.job.Priority != b.job.Priority {
		return a.job.Priority > b.job.Priority
	}
	if aStarved != bStarved {
		return aStarved
	}
	if aStarved {
		return compareJobTimeAndID(a.job, b.job) < 0
	}
	if a.gap != b.gap {
		return a.gap == gapMissing
	}
	aHas := aAvail > 0
	bHas := bAvail > 0
	if aHas != bHas {
		return aHas
	}
	if aAvail != bAvail {
		return aAvail < bAvail
	}
	if math.Abs(a.job.Req.Resources.CPU-b.job.Req.Resources.CPU) > cpuEpsilon {
		return a.job.Req.Resources.CPU > b.job.Req.Resources.CPU
	}
	if a.job.Req.Resources.Memory != b.job.Req.Resources.Memory {
		return a.job.Req.Resources.Memory > b.job.Req.Resources.Memory
	}
	return compareJobTimeAndID(a.job, b.job) < 0
}
