package autoscale

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func templateCapacity(cpu float64, memoryBytes int64, maxJobs int, nominalCapacity bool) *store.RunnerCapacity {
	if maxJobs <= 0 {
		maxJobs = 1
	}
	rc := &store.RunnerCapacity{
		Machine: store.Resources{CPU: cpu, Memory: memoryBytes},
		MaxJobs: maxJobs,
	}
	if nominalCapacity && maxJobs == 1 && cpu > 0 && memoryBytes > 0 {
		rc.Machine.Memory = store.NominalEstimatedMachineMemory(memoryBytes)
		rc.Nominal = &store.Resources{CPU: cpu, Memory: memoryBytes}
	}
	return rc
}

func templateRunner(t TemplateSnapshot) *scheduler.NativeRunner {
	pool := t.Pool
	if pool == "" {
		pool = store.DefaultPool
	}
	return &scheduler.NativeRunner{
		Name:      t.Name,
		Pool:      pool,
		Online:    true,
		Ephemeral: true,
		Spot:      t.Spot,
		Platforms: slices.Clone(t.Platforms),
		Executors: slices.Clone(t.Executors),
		Cap:       templateCapacity(t.CPU, t.MemoryBytes, t.MaxJobs, t.NominalCapacity),
		Used:      map[string]store.Resources{},
	}
}

func canAcceptNow(nr *scheduler.NativeRunner, req scheduler.Requirements) bool {
	return nr.AcceptsNow(req)
}

func placeInVirtualFleet(fleet []*virtualNode, req scheduler.Requirements) *virtualNode {
	var best *virtualNode
	for _, node := range fleet {
		if !canAcceptNow(node.runner, req) {
			continue
		}
		if best == nil || virtualBetter(node, best, req) {
			best = node
		}
	}
	if best == nil {
		return nil
	}
	best.runner.Add(req)
	return best
}

func virtualBetter(a, b *virtualNode, req scheduler.Requirements) bool {
	if scheduler.OutranksNative(a.runner, b.runner, req) {
		return true
	}
	if scheduler.OutranksNative(b.runner, a.runner, req) {
		return false
	}
	return a.runner.ID < b.runner.ID
}

func canAnyPermanentFitEmpty(permanents []*scheduler.NativeRunner, req scheduler.Requirements) bool {
	for _, nr := range permanents {
		if canAcceptNow(nr, req) {
			return true
		}
	}
	return false
}

func blockedByConcurrency(j PendingJob, repoRunning, repoMax map[int64]int, matrixRunning, matrixMax map[MatrixKey]int) string {
	if maxC := repoMax[j.RepoID]; maxC > 0 && repoRunning[j.RepoID] >= maxC {
		return fmt.Sprintf("已达仓库并发上限 (%d)", maxC)
	}
	if j.MatrixGroup != "" {
		mk := MatrixKey{RunID: j.RunID, Group: j.MatrixGroup}
		if maxP := matrixMax[mk]; maxP > 0 && matrixRunning[mk] >= maxP {
			return fmt.Sprintf("已达矩阵并发上限 (%d)", maxP)
		}
	}
	return ""
}

func recordConcurrency(j PendingJob, repoRunning map[int64]int, matrixRunning map[MatrixKey]int) {
	repoRunning[j.RepoID]++
	if j.MatrixGroup != "" {
		matrixRunning[MatrixKey{RunID: j.RunID, Group: j.MatrixGroup}]++
	}
}

func hasAvailableOnDemandTemplate(u unmetJob, templates []TemplateSnapshot, now time.Time, state *planState) bool {
	for _, t := range templates {
		if t.Spot {
			continue
		}
		if _, why := evaluateTemplate(t, u, now, state); why == "" {
			return true
		}
	}
	return false
}

func emptyRunnerFromSnapshot(r RunnerSnapshot) *scheduler.NativeRunner {
	pool := r.Pool
	if pool == "" {
		pool = store.DefaultPool
	}
	return &scheduler.NativeRunner{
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
		Used:       map[string]store.Resources{},
	}
}

func effectiveQueueGrace(t TemplateSnapshot, profile ScalePolicyProfile) time.Duration {
	if t.QueueGrace <= 0 || profile.GraceMultiplier <= 0 {
		return 0
	}
	return time.Duration(float64(t.QueueGrace) * profile.GraceMultiplier)
}

func pickBestTemplate(anchor unmetJob, anchorIdx int, unmet []unmetJob, covered []bool, templates []TemplateSnapshot, now time.Time, state *planState) (candidatePlan, bool, int, string) {
	var (
		best      candidatePlan
		hasBest   bool
		bestStage = -1
		bestWhy   = "没有匹配的云模板"
	)
	avoidSpot := anchor.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(anchor, templates, now, state)
	for _, t := range templates {
		if avoidSpot && t.Spot {
			const preemptStage = 1
			if preemptStage > bestStage {
				bestStage, bestWhy = preemptStage, "任务已被 Spot 抢占，优先回退至按需模板"
			}
			continue
		}
		stage, why := evaluateTemplate(t, anchor, now, state)
		if why != "" {
			if stage > bestStage {
				bestStage, bestWhy = stage, why
			}
			continue
		}
		cand := packOnTemplate(t, anchorIdx, unmet, covered, templates, now, state)
		if !hasBest || candidateBetter(cand, best) {
			best, hasBest = cand, true
		}
	}
	return best, hasBest, bestStage, bestWhy
}

func evaluateTemplate(t TemplateSnapshot, u unmetJob, now time.Time, state *planState) (stage int, reason string) {
	nr := templateRunner(t)
	if !canAcceptNow(nr, u.job.Req) {
		if t.Spot {
			nonSpot := t
			nonSpot.Spot = false
			if canAcceptNow(templateRunner(nonSpot), u.job.Req) {
				return 1, "Spot 模板不执行声明了 effects 的 job"
			}
		}
		return 0, "没有匹配的云模板"
	}
	prov, ok := state.provByID[t.ProviderID]
	if !ok || !prov.Enabled {
		name := prov.Name
		if name == "" {
			name = fmt.Sprintf("#%d", t.ProviderID)
		}
		return 2, fmt.Sprintf("云账号 %s 已停用", name)
	}
	if t.ScaleMode == ScaleModeOff {
		return 3, fmt.Sprintf("模板 %s 扩容模式为关闭 (off)", t.Name)
	}
	if u.gap == gapOverflow {
		if t.ScaleMode == ScaleModeMissingOnly {
			return 4, fmt.Sprintf("模板 %s 仅在缺口时扩容 (missing_only)", t.Name)
		}
		grace := effectiveQueueGrace(t, state.profile)
		if grace > 0 && now.Sub(u.job.QueuedAt) < grace {
			remain := (grace - now.Sub(u.job.QueuedAt)).Round(time.Second)
			return stageGraceWait, fmt.Sprintf("排队时间未满宽限期（还需 %s）", remain)
		}
	}
	if t.CooldownUntil != nil && now.Before(*t.CooldownUntil) {
		return 6, fmt.Sprintf("模板 %s 处于冷却期", t.Name)
	}
	if state.tplUsed[t.ID] >= t.MaxInstances {
		return 7, fmt.Sprintf("模板 %s 已达实例上限 (%d)", t.Name, t.MaxInstances)
	}
	if state.provUsed[prov.ID] >= prov.MaxInstances {
		return 8, fmt.Sprintf("云账号 %s 已达实例上限 (%d)", prov.Name, prov.MaxInstances)
	}
	if state.globalMax > 0 && state.globalUsed >= state.globalMax {
		return 9, fmt.Sprintf("已达全局实例上限 (%d)", state.globalMax)
	}
	return 0, ""
}

func templateAllowsJob(t TemplateSnapshot, u unmetJob, now time.Time, profile ScalePolicyProfile) bool {
	if t.ScaleMode == ScaleModeOff {
		return false
	}
	if u.gap == gapOverflow {
		if t.ScaleMode != ScaleModeAuto {
			return false
		}
		grace := effectiveQueueGrace(t, profile)
		if grace > 0 && now.Sub(u.job.QueuedAt) < grace {
			return false
		}
	}
	return true
}

func packOnTemplate(t TemplateSnapshot, anchorIdx int, unmet []unmetJob, covered []bool, templates []TemplateSnapshot, now time.Time, state *planState) candidatePlan {
	nr := templateRunner(t)
	simRepo := maps.Clone(state.repoRunning)
	simMatrix := maps.Clone(state.matrixRunning)
	spec := t.effectiveMachineSpec()

	cand := candidatePlan{tpl: t, trigger: TriggerOverflow}
	add := func(idx int, u unmetJob) {
		nr.Add(u.job.Req)
		recordConcurrency(u.job, simRepo, simMatrix)
		cand.indices = append(cand.indices, idx)
		cand.jobIDs = append(cand.jobIDs, u.job.ID)
		cand.usedCPU += u.job.Req.Resources.CPU
		cand.usedMem += u.job.Req.Resources.Memory
		if dur := u.job.estimateDurationFor(spec); dur > cand.waveDuration {
			cand.waveDuration = dur
		}
		if u.gap == gapMissing {
			cand.trigger = TriggerMissing
		}
	}

	add(anchorIdx, unmet[anchorIdx])
	for i := range unmet {
		if i == anchorIdx || covered[i] || !nr.SlotFree() || nr.Exclusive > 0 {
			continue
		}
		u := unmet[i]
		if t.Spot && u.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(u, templates, now, state) {
			continue
		}
		if !templateAllowsJob(t, u, now, state.profile) {
			continue
		}
		if blockedByConcurrency(u.job, simRepo, state.repoMax, simMatrix, state.matrixMax) != "" {
			continue
		}
		if !canAcceptNow(nr, u.job.Req) {
			continue
		}
		add(i, u)
	}

	cand.hasWarmDisk = state.hasWarmDisk(t, unmet[anchorIdx].job.RepoID)
	cand.bootDuration = t.effectiveBoot()
	if t.CacheDiskEnabled && !cand.hasWarmDisk {
		cand.bootDuration += t.effectiveColdCachePenalty()
	}
	retryTime, _ := t.spotRetryOverhead(cand.bootDuration, cand.waveDuration)
	cand.waveDuration += retryTime
	cand.launchCost = estimateNewVMCost(t, cand.hasWarmDisk, cand.bootDuration, cand.waveDuration-retryTime)

	cand.excessCPU = max(t.CPU-cand.usedCPU, 0)
	cand.excessMem = max(t.MemoryBytes-cand.usedMem, 0)
	if cand.launchCost > 0 {
		cand.unitCost = cand.launchCost / float64(len(cand.jobIDs))
	} else {
		cand.unitCost = t.EffectiveHourlyCostUSD() / float64(len(cand.jobIDs))
	}
	return cand
}

func candidateBetter(a, b candidatePlan) bool {
	if math.Abs(a.unitCost-b.unitCost) > costEpsilon {
		return a.unitCost < b.unitCost
	}
	if math.Abs(a.excessCPU-b.excessCPU) > cpuEpsilon {
		return a.excessCPU < b.excessCPU
	}
	if a.excessMem != b.excessMem {
		return a.excessMem < b.excessMem
	}
	if a.tpl.Priority != b.tpl.Priority {
		return a.tpl.Priority < b.tpl.Priority
	}
	if len(a.jobIDs) != len(b.jobIDs) {
		return len(a.jobIDs) > len(b.jobIDs)
	}
	return a.tpl.ID < b.tpl.ID
}

func mergeAction(actions *[]ScaleAction, idx map[actionKey]int, act ScaleAction) {
	k := actionKey{providerID: act.ProviderID, templateID: act.TemplateID, reason: act.TriggerReason}
	if i, ok := idx[k]; ok {
		(*actions)[i].Count += act.Count
		(*actions)[i].JobIDs = append((*actions)[i].JobIDs, act.JobIDs...)
		(*actions)[i].ParallelCount += act.ParallelCount
		(*actions)[i].IncrementalCostUSD += act.IncrementalCostUSD
		(*actions)[i].SavedSeconds += act.SavedSeconds
		if act.DecisionReason != "" && (*actions)[i].DecisionReason != act.DecisionReason {
			if (*actions)[i].DecisionReason == "" {
				(*actions)[i].DecisionReason = act.DecisionReason
			} else {
				(*actions)[i].DecisionReason = (*actions)[i].DecisionReason + "；" + act.DecisionReason
			}
		}
		if (*actions)[i].DecisionKind != act.DecisionKind && act.DecisionKind != "" {
			(*actions)[i].DecisionKind = DecisionCoverage + "+" + DecisionParallel
		}
		return
	}
	idx[k] = len(*actions)
	*actions = append(*actions, act)
}
