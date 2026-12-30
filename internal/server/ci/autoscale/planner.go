package autoscale

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	costEpsilon = 1e-9
	cpuEpsilon  = 1e-6
)

// ProviderSnapshot 是扩容规划时单个云账号的只读快照。
type ProviderSnapshot struct {
	ID              int64
	Name            string
	Kind            string
	Enabled         bool
	MaxInstances    int
	ActiveInstances int
}

// TemplateSnapshot 是扩容规划时单个弹性模板的只读快照。
type TemplateSnapshot struct {
	ID                        int64
	ProviderID                int64
	Name                      string
	Pool                      string
	ScaleMode                 ScaleMode
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryBytes               int64
	MaxJobs                   int
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	BootDiskSizeGB            int
	Priority                  int
	MaxInstances              int
	ActiveInstances           int
	QueueGrace                time.Duration
	CooldownUntil             *time.Time
}

// EffectiveHourlyCostUSD 返回模板包含算力、OS 授权、临时公网 IP 与系统盘分摊的等效小时成本（美元）。
func (t TemplateSnapshot) EffectiveHourlyCostUSD() float64 {
	bootDiskHourly := float64(max(t.BootDiskSizeGB, 0)) * max(t.DiskGBMonthlyUSD, 0) / hoursPerMonth
	return max(t.HourlyCostUSD, 0) +
		max(t.CPU, 0)*max(t.OSLicensePerVCPUHourlyUSD, 0) +
		max(t.EphemeralIPHourlyUSD, 0) +
		bootDiskHourly
}

// InstanceSnapshot 表示正在创建或启动中（creating / booting）的在途云实例。
type InstanceSnapshot struct {
	ID         int64
	ProviderID int64
	TemplateID int64
	State      InstanceState
}

// RunnerSnapshot 表示在线 Runner 的静态规格与当前账本。
type RunnerSnapshot struct {
	ID         int64
	Name       string
	Pool       string
	Online     bool
	Drain      bool
	Ephemeral  bool
	Spot       bool
	Platforms  []string
	Executors  []string
	Cap        *store.RunnerCapacity
	LegacyFree *store.Resources
	Used       map[string]store.Resources
	Running    int
	Exclusive  int
}

// MatrixKey 唯一标识一次 run 中的矩阵 job 组。
type MatrixKey struct {
	RunID int64
	Group string
}

// PendingJob 是待评估扩容的排队任务快照。
type PendingJob struct {
	ID             int64
	RepoID         int64
	RunID          int64
	MatrixGroup    string
	Priority       int
	PreemptedCount int
	CreatedAt      time.Time
	QueuedAt       time.Time
	Req            scheduler.Requirements
}

// PlanInput 是纯函数扩容规划器的完整输入。
type PlanInput struct {
	GlobalEnabled      bool
	GlobalMaxInstances int
	Now                time.Time
	Providers          []ProviderSnapshot
	Templates          []TemplateSnapshot
	InFlightInstances  []InstanceSnapshot
	Runners            []RunnerSnapshot
	PendingJobs        []PendingJob
	RepoRunning        map[int64]int
	RepoMaxConcurrency map[int64]int
	MatrixRunning      map[MatrixKey]int
	MatrixMaxParallel  map[MatrixKey]int
}

// ScaleAction 是规划器输出的一条按模板扩容指令。
type ScaleAction struct {
	ProviderID    int64
	TemplateID    int64
	Count         int
	TriggerReason string
	JobIDs        []int64
}

// PlanOutput 是规划器的输出结果：扩容指令列表与未触发扩容任务的解释原因。
type PlanOutput struct {
	Actions    []ScaleAction
	JobReasons map[int64]string
}

type gapKind int

const (
	gapMissing gapKind = iota + 1
	gapOverflow
)

type unmetJob struct {
	job PendingJob
	gap gapKind
}

type virtualNode struct {
	runner   *scheduler.NativeRunner
	inFlight bool
}

type planState struct {
	globalMax     int
	globalUsed    int
	provByID      map[int64]ProviderSnapshot
	provUsed      map[int64]int
	tplUsed       map[int64]int
	repoRunning   map[int64]int
	repoMax       map[int64]int
	matrixRunning map[MatrixKey]int
	matrixMax     map[MatrixKey]int
}

type candidatePlan struct {
	tpl       TemplateSnapshot
	indices   []int
	jobIDs    []int64
	usedCPU   float64
	usedMem   int64
	trigger   string
	excessCPU float64
	excessMem int64
	unitCost  float64
}

type actionKey struct {
	providerID int64
	templateID int64
	reason     string
}

// Plan 根据当前队列、在线 Runner、在途实例、并发配额与模板策略，计算本次需要扩容的云实例计划。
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
	fleet, emptyPermanents := buildVirtualFleet(in.Runners, in.InFlightInstances, tplByID)

	var unmet []unmetJob
	for _, j := range jobs {
		if why := blockedByConcurrency(j, state.repoRunning, state.repoMax, state.matrixRunning, state.matrixMax); why != "" {
			out.JobReasons[j.ID] = why
			continue
		}
		if placeInVirtualFleet(fleet, j.Req) {
			recordConcurrency(j, state.repoRunning, state.matrixRunning)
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

	covered := make([]bool, len(unmet))
	actionIdx := map[actionKey]int{}
	for i, u := range unmet {
		if covered[i] {
			continue
		}
		if why := blockedByConcurrency(u.job, state.repoRunning, state.repoMax, state.matrixRunning, state.matrixMax); why != "" {
			out.JobReasons[u.job.ID] = why
			covered[i] = true
			continue
		}

		best, ok, reason := pickBestTemplate(u, i, unmet, covered, in.Templates, in.Now, state)
		if !ok {
			out.JobReasons[u.job.ID] = reason
			covered[i] = true
			continue
		}

		state.globalUsed++
		state.provUsed[best.tpl.ProviderID]++
		state.tplUsed[best.tpl.ID]++
		for _, idx := range best.indices {
			covered[idx] = true
			recordConcurrency(unmet[idx].job, state.repoRunning, state.matrixRunning)
		}
		mergeAction(&out.Actions, actionIdx, ScaleAction{
			ProviderID:    best.tpl.ProviderID,
			TemplateID:    best.tpl.ID,
			Count:         1,
			TriggerReason: best.trigger,
			JobIDs:        best.jobIDs,
		})
	}
	return out
}

func newPlanState(in PlanInput) *planState {
	s := &planState{
		globalMax:     in.GlobalMaxInstances,
		provByID:      make(map[int64]ProviderSnapshot, len(in.Providers)),
		provUsed:      make(map[int64]int, len(in.Providers)),
		tplUsed:       make(map[int64]int, len(in.Templates)),
		repoRunning:   maps.Clone(in.RepoRunning),
		repoMax:       in.RepoMaxConcurrency,
		matrixRunning: maps.Clone(in.MatrixRunning),
		matrixMax:     in.MatrixMaxParallel,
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
	}
	return s
}

func effectiveCreatedAt(j PendingJob) time.Time {
	if !j.CreatedAt.IsZero() {
		return j.CreatedAt
	}
	return j.QueuedAt
}

func sortPendingJobs(in []PendingJob) []PendingJob {
	jobs := slices.Clone(in)
	slices.SortFunc(jobs, func(a, b PendingJob) int {
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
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
	})
	return jobs
}

func buildVirtualFleet(runners []RunnerSnapshot, inFlight []InstanceSnapshot, tplByID map[int64]TemplateSnapshot) (fleet []*virtualNode, emptyPermanents []*scheduler.NativeRunner) {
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
		fleet = append(fleet, &virtualNode{runner: nr})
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
	for _, inst := range inFlight {
		if inst.State != "" && inst.State != InstanceCreating && inst.State != InstanceBooting {
			continue
		}
		t, ok := tplByID[inst.TemplateID]
		if !ok {
			continue
		}
		nr := templateRunner(t)
		nr.ID = inst.ID
		fleet = append(fleet, &virtualNode{runner: nr, inFlight: true})
	}
	return fleet, emptyPermanents
}

func templateRunner(t TemplateSnapshot) *scheduler.NativeRunner {
	pool := t.Pool
	if pool == "" {
		pool = store.DefaultPool
	}
	maxJobs := t.MaxJobs
	if maxJobs <= 0 {
		maxJobs = 1
	}
	return &scheduler.NativeRunner{
		Name:      t.Name,
		Pool:      pool,
		Online:    true,
		Ephemeral: true,
		Spot:      t.Spot,
		Platforms: slices.Clone(t.Platforms),
		Executors: slices.Clone(t.Executors),
		Cap: &store.RunnerCapacity{
			Machine: store.Resources{CPU: t.CPU, Memory: t.MemoryBytes},
			MaxJobs: maxJobs,
		},
		Used: map[string]store.Resources{},
	}
}

func canAcceptNow(nr *scheduler.NativeRunner, req scheduler.Requirements) bool {
	return nr.AcceptsNow(req)
}

func placeInVirtualFleet(fleet []*virtualNode, req scheduler.Requirements) bool {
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
		return false
	}
	best.runner.Add(req)
	return true
}

func virtualBetter(a, b *virtualNode, req scheduler.Requirements) bool {
	if a.inFlight != b.inFlight {
		return !a.inFlight
	}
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

func pickBestTemplate(anchor unmetJob, anchorIdx int, unmet []unmetJob, covered []bool, templates []TemplateSnapshot, now time.Time, state *planState) (candidatePlan, bool, string) {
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
	return best, hasBest, bestWhy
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
		if t.QueueGrace > 0 && now.Sub(u.job.QueuedAt) < t.QueueGrace {
			remain := (t.QueueGrace - now.Sub(u.job.QueuedAt)).Round(time.Second)
			return 5, fmt.Sprintf("排队时间未满宽限期（还需 %s）", remain)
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

func templateAllowsJob(t TemplateSnapshot, u unmetJob, now time.Time) bool {
	if t.ScaleMode == ScaleModeOff {
		return false
	}
	if u.gap == gapOverflow {
		if t.ScaleMode != ScaleModeAuto {
			return false
		}
		if t.QueueGrace > 0 && now.Sub(u.job.QueuedAt) < t.QueueGrace {
			return false
		}
	}
	return true
}

func packOnTemplate(t TemplateSnapshot, anchorIdx int, unmet []unmetJob, covered []bool, templates []TemplateSnapshot, now time.Time, state *planState) candidatePlan {
	nr := templateRunner(t)
	simRepo := maps.Clone(state.repoRunning)
	simMatrix := maps.Clone(state.matrixRunning)

	cand := candidatePlan{tpl: t, trigger: TriggerOverflow}
	add := func(idx int, u unmetJob) {
		nr.Add(u.job.Req)
		recordConcurrency(u.job, simRepo, simMatrix)
		cand.indices = append(cand.indices, idx)
		cand.jobIDs = append(cand.jobIDs, u.job.ID)
		cand.usedCPU += u.job.Req.Resources.CPU
		cand.usedMem += u.job.Req.Resources.Memory
		if u.gap == gapMissing {
			cand.trigger = TriggerMissing
		}
	}

	add(anchorIdx, unmet[anchorIdx])
	for i := anchorIdx + 1; i < len(unmet); i++ {
		if covered[i] || !nr.SlotFree() || nr.Exclusive > 0 {
			continue
		}
		u := unmet[i]
		if t.Spot && u.job.PreemptedCount >= 1 && hasAvailableOnDemandTemplate(u, templates, now, state) {
			continue
		}
		if !templateAllowsJob(t, u, now) {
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

	cand.excessCPU = max(t.CPU-cand.usedCPU, 0)
	cand.excessMem = max(t.MemoryBytes-cand.usedMem, 0)
	cand.unitCost = t.EffectiveHourlyCostUSD() / float64(len(cand.jobIDs))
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
	if pos, ok := idx[k]; ok {
		(*actions)[pos].Count += act.Count
		(*actions)[pos].JobIDs = append((*actions)[pos].JobIDs, act.JobIDs...)
		return
	}
	idx[k] = len(*actions)
	*actions = append(*actions, act)
}
