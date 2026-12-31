package autoscale

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func templateCapacity(cpu float64, memoryBytes int64) *store.RunnerCapacity {
	rc := &store.RunnerCapacity{
		Machine: store.Resources{CPU: cpu, Memory: memoryBytes},
		MaxJobs: 1,
	}
	if cpu > 0 && memoryBytes > 0 {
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
		Cap:       templateCapacity(t.CPU, t.MemoryBytes),
	}
}

func canAcceptNow(nr *scheduler.NativeRunner, req scheduler.Requirements) bool {
	return nr.AcceptsNow(req)
}

func placeInVirtualFleet(fleet []*virtualNode, req scheduler.Requirements) *virtualNode {
	var best *virtualNode
	for _, node := range fleet {
		if node.runner.Running > 0 || !canAcceptNow(node.runner, req) {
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
	}
}

func effectiveQueueGrace(t TemplateSnapshot) time.Duration {
	if t.QueueGrace <= 0 {
		return 0
	}
	return t.QueueGrace
}

func pickBestTemplate(u unmetJob, templates []TemplateSnapshot, now time.Time, state *planState) (candidatePlan, bool, int, string) {
	var (
		best      candidatePlan
		hasBest   bool
		bestStage = -1
		bestWhy   = "没有匹配的云模板"
	)
	avoidSpot := u.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(u, templates, now, state)
	for _, t := range templates {
		if avoidSpot && t.Spot {
			const preemptStage = 1
			if preemptStage > bestStage {
				bestStage, bestWhy = preemptStage, "任务已被 Spot 抢占，优先回退至按需模板"
			}
			continue
		}
		stage, why := evaluateTemplate(t, u, now, state)
		if why != "" {
			if stage > bestStage {
				bestStage, bestWhy = stage, why
			}
			continue
		}
		cand := buildCandidatePlan(t, u, state)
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
		grace := effectiveQueueGrace(t)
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

func buildCandidatePlan(t TemplateSnapshot, u unmetJob, state *planState) candidatePlan {
	trigger := TriggerOverflow
	if u.gap == gapMissing {
		trigger = TriggerMissing
	}
	hasWarmDisk := state.hasWarmDisk(t, u.job.RepoID)
	bootDur := t.effectiveBoot()
	if t.CacheDiskEnabled && !hasWarmDisk {
		bootDur += t.effectiveColdCachePenalty()
	}
	execDur := u.job.estimateDurationFor(t.effectiveMachineSpec())
	launchCost := estimateNewVMCost(t, hasWarmDisk, bootDur, execDur)
	unitCost := launchCost
	if unitCost <= 0 {
		unitCost = t.EffectiveHourlyCostUSD()
	}
	return candidatePlan{
		tpl:          t,
		trigger:      trigger,
		excessCPU:    max(t.CPU-u.job.Req.Resources.CPU, 0),
		excessMem:    max(t.MemoryBytes-u.job.Req.Resources.Memory, 0),
		unitCost:     unitCost,
		hasWarmDisk:  hasWarmDisk,
		bootDuration: bootDur,
		launchCost:   launchCost,
	}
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
	return a.tpl.ID < b.tpl.ID
}

func mergeAction(actions *[]ScaleAction, idx map[actionKey]int, act ScaleAction) {
	k := actionKey{providerID: act.ProviderID, templateID: act.TemplateID, reason: act.TriggerReason}
	if i, ok := idx[k]; ok {
		(*actions)[i].Count += act.Count
		(*actions)[i].JobIDs = append((*actions)[i].JobIDs, act.JobIDs...)
		return
	}
	idx[k] = len(*actions)
	*actions = append(*actions, act)
}
