package autoscale

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func buildOnlineFleet(runners []RunnerSnapshot, tplByID map[int64]TemplateSnapshot) (fleet []*virtualNode, emptyPermanents []*scheduler.NativeRunner) {
	for _, r := range runners {
		if !r.Online || r.Drain {
			continue
		}
		pool := r.Pool
		if pool == "" {
			pool = store.DefaultPool
		}
		used := maps.Clone(r.Used)
		if used == nil {
			used = map[string]store.Resources{}
		}
		machineSpec := strings.TrimSpace(r.MachineSpec)
		if machineSpec == "" && r.TemplateID > 0 {
			if tpl, ok := tplByID[r.TemplateID]; ok {
				machineSpec = tpl.effectiveMachineSpec()
			}
		}
		nr := &scheduler.NativeRunner{
			ID:         r.ID,
			Name:       r.Name,
			Pool:       pool,
			Online:     true,
			Ephemeral:  r.Ephemeral,
			Spot:       r.Spot,
			Platforms:  slices.Clone(r.Platforms),
			Executors:  slices.Clone(r.Executors),
			Cap:        r.Cap,
			LegacyFree: r.LegacyFree,
			Used:       used,
			Running:    r.Running,
			Exclusive:  r.Exclusive,
		}
		fleet = append(fleet, &virtualNode{runner: nr, machineSpec: machineSpec})
		if !r.Ephemeral {
			emptyPermanents = append(emptyPermanents, &scheduler.NativeRunner{
				ID:        r.ID,
				Name:      r.Name,
				Pool:      pool,
				Online:    true,
				Platforms: slices.Clone(r.Platforms),
				Executors: slices.Clone(r.Executors),
				Cap:       r.Cap,
				Used:      map[string]store.Resources{},
			})
		}
	}
	return fleet, emptyPermanents
}

func buildTimelinePool(
	runners []RunnerSnapshot,
	runningJobs []RunningJobEstimate,
	placedByRunner map[int64]*onlinePlacement,
	inFlight []InstanceSnapshot,
	tplByID map[int64]TemplateSnapshot,
	now time.Time,
) []*timelineRunner {
	pool := buildOnlineTimelineRunners(runners, runningJobs, placedByRunner, tplByID, now)
	pool = append(pool, buildInFlightTimelineRunners(inFlight, tplByID, now)...)
	slices.SortFunc(pool, func(a, b *timelineRunner) int {
		return cmp.Compare(a.key, b.key)
	})
	return pool
}

func buildOnlineTimelineRunners(
	runners []RunnerSnapshot,
	runningJobs []RunningJobEstimate,
	placedByRunner map[int64]*onlinePlacement,
	tplByID map[int64]TemplateSnapshot,
	now time.Time,
) []*timelineRunner {
	remByRunner := make(map[int64]time.Duration, len(runningJobs))
	hasEst := make(map[int64]bool, len(runningJobs))
	runsByRunner := make(map[int64]map[int64]bool, len(runningJobs))
	for _, est := range runningJobs {
		rem := est.effectiveRemaining()
		if !hasEst[est.RunnerID] || rem > remByRunner[est.RunnerID] {
			remByRunner[est.RunnerID] = rem
			hasEst[est.RunnerID] = true
		}
		if est.RunID > 0 {
			if runsByRunner[est.RunnerID] == nil {
				runsByRunner[est.RunnerID] = map[int64]bool{}
			}
			runsByRunner[est.RunnerID][est.RunID] = true
		}
	}

	var pool []*timelineRunner
	for _, r := range runners {
		pl := placedByRunner[r.ID]
		if !r.Online || r.Drain || (r.Running <= 0 && (pl == nil || pl.placed == 0)) {
			continue
		}
		avail := onlineRunnerAvailableAt(r, hasEst[r.ID], remByRunner[r.ID], pl)
		runIDs := mergeRunIDs(runsByRunner[r.ID], pl)
		tr := &timelineRunner{
			key:         r.ID,
			kind:        timelinePermanent,
			emptyRunner: emptyRunnerFromSnapshot(r),
			availableAt: avail,
			machineSpec: strings.TrimSpace(r.MachineSpec),
			runIDs:      runIDs,
		}
		if r.Ephemeral {
			attachEphemeralTimelineCost(tr, r, tplByID, avail, now)
		}
		pool = append(pool, tr)
	}
	return pool
}

func onlineRunnerAvailableAt(r RunnerSnapshot, hasEst bool, estRem time.Duration, pl *onlinePlacement) time.Duration {
	var avail time.Duration
	if r.Running > 0 {
		if hasEst {
			avail = estRem
		} else {
			avail = defaultEstimatedJobDuration
		}
	}
	if pl != nil && pl.placed > 0 {
		avail = max(avail, pl.maxDuration)
	}
	return avail
}

func mergeRunIDs(base map[int64]bool, pl *onlinePlacement) map[int64]bool {
	runIDs := maps.Clone(base)
	if pl == nil || len(pl.runIDs) == 0 {
		return runIDs
	}
	if runIDs == nil {
		runIDs = make(map[int64]bool, len(pl.runIDs))
	}
	maps.Copy(runIDs, pl.runIDs)
	return runIDs
}

func attachEphemeralTimelineCost(tr *timelineRunner, r RunnerSnapshot, tplByID map[int64]TemplateSnapshot, avail time.Duration, now time.Time) {
	tr.kind = timelineOnlineEphemeral
	tpl, ok := tplByID[r.TemplateID]
	if !ok {
		return
	}
	spec := tpl.costSpec()
	tr.costSpec = &spec
	tr.bootDuration = tpl.effectiveBoot()
	tr.fastIdle = tpl.FastIdleTimeout
	tr.spotPreemptRate = tpl.effectiveSpotPreemptRate()
	if tr.machineSpec == "" {
		tr.machineSpec = tpl.effectiveMachineSpec()
	}
	var elapsed time.Duration
	if !r.CreatedAt.IsZero() && !now.IsZero() && now.After(r.CreatedAt) {
		elapsed = now.Sub(r.CreatedAt)
	}
	tr.baseRuntimeSec = int64(math.Ceil((elapsed + avail + tpl.FastIdleTimeout).Seconds()))
}

func buildInFlightTimelineRunners(inFlight []InstanceSnapshot, tplByID map[int64]TemplateSnapshot, now time.Time) []*timelineRunner {
	var pool []*timelineRunner
	for _, inst := range inFlight {
		if inst.State != "" && inst.State != InstanceCreating && inst.State != InstanceBooting {
			continue
		}
		tpl, ok := tplByID[inst.TemplateID]
		if !ok {
			continue
		}
		bootDur := inst.EstimatedBoot
		if bootDur <= 0 {
			bootDur = tpl.effectiveBoot()
			if tpl.CacheDiskEnabled && !inst.HasWarmDisk {
				bootDur += tpl.effectiveColdCachePenalty()
			}
		}
		var elapsed time.Duration
		if !inst.CreatedAt.IsZero() && !now.IsZero() && now.After(inst.CreatedAt) {
			elapsed = now.Sub(inst.CreatedAt)
		}
		readyIn := max(bootDur-elapsed, 0)
		spec := tpl.costSpec()
		nr := templateRunner(tpl)
		nr.ID = inst.ID
		empty := templateRunner(tpl)
		empty.ID = inst.ID
		pool = append(pool, &timelineRunner{
			key:              100_000 + inst.ID,
			kind:             timelineInFlight,
			emptyRunner:      empty,
			firstWaveRunner:  nr,
			firstWaveReadyAt: readyIn,
			availableAt:      readyIn,
			bootDuration:     bootDur,
			machineSpec:      tpl.effectiveMachineSpec(),
			costSpec:         &spec,
			baseRuntimeSec:   int64(math.Ceil((elapsed + readyIn + tpl.FastIdleTimeout).Seconds())),
			fastIdle:         tpl.FastIdleTimeout,
			spotPreemptRate:  tpl.effectiveSpotPreemptRate(),
		})
	}
	return pool
}

func placeInFlightFirstWave(pool []*timelineRunner, job PendingJob, avoidSpot bool) bool {
	var best *timelineRunner
	for _, tr := range pool {
		if tr.firstWaveRunner == nil {
			continue
		}
		if avoidSpot && tr.firstWaveRunner.Spot {
			continue
		}
		if !canAcceptNow(tr.firstWaveRunner, job.Req) {
			continue
		}
		if best == nil || inFlightWaveBetter(tr, best, job.Req) {
			best = tr
		}
	}
	if best == nil {
		return false
	}
	best.firstWaveRunner.Add(job.Req)
	dur := job.estimateDurationFor(best.machineSpec)
	finish := best.firstWaveReadyAt + dur
	if finish > best.availableAt {
		deltaSec := int64(math.Ceil((finish - best.availableAt).Seconds()))
		best.availableAt = finish
		best.baseRuntimeSec += deltaSec
	}
	best.addRunID(job.RunID)
	return true
}

func inFlightWaveBetter(a, b *timelineRunner, req scheduler.Requirements) bool {
	if a.firstWaveReadyAt != b.firstWaveReadyAt {
		return a.firstWaveReadyAt < b.firstWaveReadyAt
	}
	if scheduler.OutranksNative(a.firstWaveRunner, b.firstWaveRunner, req) {
		return true
	}
	if scheduler.OutranksNative(b.firstWaveRunner, a.firstWaveRunner, req) {
		return false
	}
	return a.key < b.key
}

func compatibleTimelineRunners(pool []*timelineRunner, req scheduler.Requirements, avoidSpot bool) []*timelineRunner {
	var out []*timelineRunner
	for _, tr := range pool {
		if avoidSpot && tr.emptyRunner.Spot {
			continue
		}
		if !canAcceptNow(tr.emptyRunner, req) {
			continue
		}
		out = append(out, tr)
	}
	return out
}

func assignSerialOnTimeline(compat []*timelineRunner, job PendingJob) *timelineRunner {
	var best *timelineRunner
	var bestFinish time.Duration
	for _, tr := range compat {
		finish := tr.availableAt + tr.expectedExecTime(job)
		if best == nil || finish < bestFinish || (finish == bestFinish && tr.key < best.key) {
			best = tr
			bestFinish = finish
		}
	}
	if best == nil {
		return nil
	}
	dur := job.estimateDurationFor(best.machineSpec)
	retryTime, _ := best.spotRetryOverhead(dur)
	best.availableAt += dur + retryTime
	best.baseRuntimeSec += int64(math.Ceil(dur.Seconds()))
	best.addRunID(job.RunID)
	return best
}

func collectBatchTail(
	anchor unmetJob,
	anchorIdx int,
	tpl TemplateSnapshot,
	unmet []unmetJob,
	covered []bool,
	now time.Time,
	state *planState,
) []PendingJob {
	tail := []PendingJob{anchor.job}
	tplRunner := templateRunner(tpl)
	simRepo := maps.Clone(state.repoRunning)
	simMatrix := maps.Clone(state.matrixRunning)
	recordConcurrency(anchor.job, simRepo, simMatrix)
	for i, u := range unmet {
		if i == anchorIdx || covered[i] {
			continue
		}
		if !canAcceptNow(tplRunner, u.job.Req) {
			continue
		}
		if !templateAllowsJob(tpl, u, now, state.profile) {
			continue
		}
		if tpl.Spot && u.job.PreemptedCount >= 1 {
			continue
		}
		if blockedByConcurrency(u.job, simRepo, state.repoMax, simMatrix, state.matrixMax) != "" {
			continue
		}
		tail = append(tail, u.job)
	}
	return tail
}

type simSlot struct {
	tr        *timelineRunner
	avail     time.Duration
	addedExec time.Duration
	touched   bool
	sameRun   bool
}

func initSimSlots(pool []*timelineRunner, anchorRunID int64) []simSlot {
	slots := make([]simSlot, 0, len(pool))
	for _, tr := range pool {
		slots = append(slots, simSlot{
			tr:      tr,
			avail:   tr.availableAt,
			sameRun: anchorRunID > 0 && tr.runIDs[anchorRunID],
		})
	}
	return slots
}

func earliestFinishSlot(slots []simSlot, bj PendingJob, avoidSpot bool) (int, time.Duration) {
	bestSlot := -1
	var bestFinish time.Duration
	for i := range slots {
		tr := slots[i].tr
		if avoidSpot && tr.emptyRunner.Spot {
			continue
		}
		if !canAcceptNow(tr.emptyRunner, bj.Req) {
			continue
		}
		finish := slots[i].avail + tr.expectedExecTime(bj)
		if bestSlot < 0 || finish < bestFinish || (finish == bestFinish && tr.key < slots[bestSlot].tr.key) {
			bestSlot = i
			bestFinish = finish
		}
	}
	return bestSlot, bestFinish
}

func assignToSimSlot(slots []simSlot, idx int, bj PendingJob) {
	tr := slots[idx].tr
	dur := bj.estimateDurationFor(tr.machineSpec)
	retryTime, _ := tr.spotRetryOverhead(dur)
	slots[idx].avail += dur + retryTime
	slots[idx].addedExec += dur
	slots[idx].touched = true
}

func simulateSerialSchedule(pool []*timelineRunner, tail []PendingJob, anchorRunID int64, avoidSpot bool) []simSlot {
	slots := initSimSlots(pool, anchorRunID)
	for _, bj := range tail {
		if idx, _ := earliestFinishSlot(slots, bj, avoidSpot); idx >= 0 {
			assignToSimSlot(slots, idx, bj)
		}
	}
	return slots
}

func simulateParallelSchedule(pool []*timelineRunner, tail []PendingJob, anchorRunID int64, cand candidatePlan, avoidSpot bool) (slots []simSlot, newAvail, newExec time.Duration) {
	slots = initSimSlots(pool, anchorRunID)
	newSpec := cand.tpl.effectiveMachineSpec()
	newAvail = cand.bootDuration
	newRunner := templateRunner(cand.tpl)
	for _, bj := range tail {
		bestSlot, bestFinish := earliestFinishSlot(slots, bj, avoidSpot)
		if canAcceptNow(newRunner, bj.Req) {
			newDur := bj.estimateDurationFor(newSpec)
			retryTime, _ := cand.tpl.spotRetryOverhead(cand.bootDuration, newDur)
			newFinish := newAvail + newDur + retryTime
			if bestSlot < 0 || newFinish < bestFinish {
				newAvail = newFinish
				newExec += newDur
				continue
			}
		}
		if bestSlot >= 0 {
			assignToSimSlot(slots, bestSlot, bj)
		}
	}
	return slots, newAvail, newExec
}

func evaluateParallelVsSerial(
	anchor unmetJob,
	anchorIdx int,
	cand candidatePlan,
	unmet []unmetJob,
	covered []bool,
	timelinePool []*timelineRunner,
	compat []*timelineRunner,
	avoidSpot bool,
	now time.Time,
	state *planState,
) parallelEval {
	tail := collectBatchTail(anchor, anchorIdx, cand.tpl, unmet, covered, now, state)

	earliest := compat[0].availableAt
	for _, tr := range compat[1:] {
		if tr.availableAt < earliest {
			earliest = tr.availableAt
		}
	}

	slotsS := simulateSerialSchedule(timelinePool, tail, anchor.job.RunID, avoidSpot)
	slotsP, newAvail, newExec := simulateParallelSchedule(timelinePool, tail, anchor.job.RunID, cand, avoidSpot)

	var makespanS, makespanP time.Duration
	var costS, costP float64
	for i := range slotsS {
		if slotsS[i].touched || slotsP[i].touched || slotsS[i].sameRun {
			makespanS = max(makespanS, slotsS[i].avail)
			makespanP = max(makespanP, slotsP[i].avail)
		}
		costS += slotsS[i].tr.marginalCostUSD(slotsS[i].addedExec)
		costP += slotsP[i].tr.marginalCostUSD(slotsP[i].addedExec)
	}
	if newExec > 0 {
		makespanP = max(makespanP, newAvail)
		costP += estimateNewVMCost(cand.tpl, cand.hasWarmDisk, cand.bootDuration, newExec)
	}

	return decideParallelGate(cand.tpl.Name, state.profile, earliest, max(makespanS-makespanP, 0), costP-costS, newExec)
}

func decideParallelGate(tplName string, profile ScalePolicyProfile, earliest, batchSaved time.Duration, deltaCost float64, newExec time.Duration) parallelEval {
	var costPerSavedMin float64
	if batchSaved > 0 && deltaCost > 0 {
		costPerSavedMin = deltaCost / (batchSaved.Seconds() / 60.0)
	}

	if newExec <= 0 || batchSaved <= 0 {
		return parallelEval{
			allow:             false,
			batchSaved:        0,
			deltaCostUSD:      deltaCost,
			earliestAvailable: earliest,
			reason: fmt.Sprintf("已有兼容机器预计 %s 内空闲，并行加开 %s 无法缩短整批完工时间，优先复用",
				earliest.Round(time.Second), tplName),
		}
	}
	if profile.MinParallelTimeSaved > 0 && batchSaved < profile.MinParallelTimeSaved {
		return parallelEval{
			allow:              false,
			batchSaved:         batchSaved,
			deltaCostUSD:       deltaCost,
			costPerSavedMinute: costPerSavedMin,
			earliestAvailable:  earliest,
			reason: fmt.Sprintf("已有兼容机器预计 %s 内空闲，并行加开 %s 仅缩短整批完工 %s（低于策略阈值 %s，增量成本 $%.4f），优先复用",
				earliest.Round(time.Second), tplName, batchSaved.Round(time.Second),
				profile.MinParallelTimeSaved.Round(time.Second), deltaCost),
		}
	}
	if deltaCost > 0 && profile.MaxParallelCostPerSavedMinute > 0 && costPerSavedMin > profile.MaxParallelCostPerSavedMinute {
		return parallelEval{
			allow:              false,
			batchSaved:         batchSaved,
			deltaCostUSD:       deltaCost,
			costPerSavedMinute: costPerSavedMin,
			earliestAvailable:  earliest,
			reason: fmt.Sprintf("并行加开 %s 预计缩短整批完工 %s，但增量成本 $%.4f（$%.4f/分钟高于策略上限 $%.4f/分钟），优先复用",
				tplName, batchSaved.Round(time.Second), deltaCost, costPerSavedMin, profile.MaxParallelCostPerSavedMinute),
		}
	}
	return parallelEval{
		allow:              true,
		batchSaved:         batchSaved,
		deltaCostUSD:       deltaCost,
		costPerSavedMinute: costPerSavedMin,
		earliestAvailable:  earliest,
		reason: fmt.Sprintf("并行加开 %s 预计缩短整批完工 %s（增量成本 $%.4f，$%.4f/分钟）",
			tplName, batchSaved.Round(time.Second), deltaCost, max(costPerSavedMin, 0)),
	}
}

func estimateNewVMCost(t TemplateSnapshot, hasWarmDisk bool, bootDur, execDur time.Duration) float64 {
	totalRuntime := bootDur + execDur + t.FastIdleTimeout
	runtimeSec := int64(math.Ceil(totalRuntime.Seconds()))
	vmCost := EstimateInstanceCost(t.costSpec(), runtimeSec).TotalUSD
	var diskCost float64
	if t.CacheDiskEnabled && !hasWarmDisk {
		diskCost = t.coldCacheDiskIncrementalCost()
	}
	_, spotRetryCost := t.spotRetryOverhead(bootDur, execDur)
	return vmCost + diskCost + spotRetryCost
}
