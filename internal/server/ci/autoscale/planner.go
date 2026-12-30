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

const (
	costEpsilon                  = 1e-9
	cpuEpsilon                   = 1e-6
	defaultEstimatedBoot         = 60 * time.Second
	defaultEstimatedJobDuration  = 120 * time.Second
	minStarvationThreshold       = 10 * time.Minute
	defaultColdCachePenalty      = 30 * time.Second
	defaultCacheDiskRetentionSec = 12 * 3600
	maxSpotPreemptRate           = 0.5
	machineSpecMinSamples        = 3
	stageGraceWait               = 5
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

// WarmCacheDiskSnapshot 表示当前可立即认领的空闲未冷却缓存数据盘快照。
type WarmCacheDiskSnapshot struct {
	ProviderID int64
	ArchKey    string
	DiskType   string
	SizeGB     int
	Zone       string
	LastRepoID int64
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
	NominalCapacity           bool
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	BootDiskSizeGB            int
	MinBillingSeconds         int
	Priority                  int
	MaxInstances              int
	ActiveInstances           int
	QueueGrace                time.Duration
	EstimatedBoot             time.Duration
	CooldownUntil             *time.Time
	MachineSpec               string
	CacheDiskEnabled          bool
	CacheDiskSizeGB           int
	CacheDiskType             string
	ArchKey                   string
	Zones                     []string
	ColdCachePenalty          time.Duration
	WarmCacheDisks            int
	SpotPreemptRate           float64
	FastIdleTimeout           time.Duration
}

func (t TemplateSnapshot) effectiveBoot() time.Duration {
	if t.EstimatedBoot > 0 {
		return t.EstimatedBoot
	}
	return defaultEstimatedBoot
}

func (t TemplateSnapshot) effectiveMachineSpec() string {
	if s := strings.TrimSpace(t.MachineSpec); s != "" {
		return s
	}
	return strings.TrimSpace(t.Name)
}

func (t TemplateSnapshot) effectiveArchKey() string {
	if s := strings.TrimSpace(t.ArchKey); s != "" {
		return s
	}
	return templateArchKey(t.Platforms)
}

func (t TemplateSnapshot) effectiveColdCachePenalty() time.Duration {
	if t.ColdCachePenalty > 0 {
		return t.ColdCachePenalty
	}
	return defaultColdCachePenalty
}

func (t TemplateSnapshot) effectiveSpotPreemptRate() float64 {
	if !t.Spot || t.SpotPreemptRate <= 0 {
		return 0
	}
	return min(t.SpotPreemptRate, maxSpotPreemptRate)
}

func computeSpotRetryOverhead(spec InstanceCostSpec, preemptRate float64, bootDur, execDur time.Duration) (retryTime time.Duration, retryCostUSD float64) {
	if preemptRate <= 0 || execDur <= 0 {
		return 0, 0
	}
	p := min(preemptRate, maxSpotPreemptRate)
	expectedRetries := p / (1.0 - p)
	wastedPerAttempt := bootDur + execDur/2
	retryTime = time.Duration(expectedRetries * float64(wastedPerAttempt))
	wastedSec := int64(math.Ceil(wastedPerAttempt.Seconds()))
	retryCostUSD = expectedRetries * EstimateInstanceCost(spec, wastedSec).TotalUSD
	return retryTime, retryCostUSD
}

func (t TemplateSnapshot) spotRetryOverhead(bootDur, execDur time.Duration) (retryTime time.Duration, retryCostUSD float64) {
	return computeSpotRetryOverhead(t.costSpec(), t.effectiveSpotPreemptRate(), bootDur, execDur)
}

func (t TemplateSnapshot) coldCacheDiskIncrementalCost() float64 {
	if !t.CacheDiskEnabled || t.CacheDiskSizeGB <= 0 || t.DiskGBMonthlyUSD <= 0 {
		return 0
	}
	return EstimateCacheDiskCost(t.CacheDiskSizeGB, t.DiskGBMonthlyUSD, defaultCacheDiskRetentionSec)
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
	ID            int64
	ProviderID    int64
	TemplateID    int64
	State         InstanceState
	CreatedAt     time.Time
	HasWarmDisk   bool
	EstimatedBoot time.Duration
}

// RunnerSnapshot 表示在线 Runner 的静态规格与当前账本。
type RunnerSnapshot struct {
	ID          int64
	Name        string
	Pool        string
	Online      bool
	Drain       bool
	Ephemeral   bool
	Spot        bool
	TemplateID  int64
	MachineSpec string
	CreatedAt   time.Time
	Platforms   []string
	Executors   []string
	Cap         *store.RunnerCapacity
	LegacyFree  *store.Resources
	Used        map[string]store.Resources
	Running     int
	Exclusive   int
}

// MatrixKey 唯一标识一次 run 中的矩阵 job 组。
type MatrixKey struct {
	RunID int64
	Group string
}

// RunningJobEstimate 描述在途运行中任务的已运行耗时与历史预估总耗时。
type RunningJobEstimate struct {
	RunnerID       int64
	RunID          int64
	Elapsed        time.Duration
	EstimatedTotal time.Duration
}

// Remaining 返回该在途任务的预计剩余耗时（下界为 0）；无有效预估时返回 0。
func (e RunningJobEstimate) Remaining() time.Duration {
	if e.EstimatedTotal <= 0 {
		return 0
	}
	return max(e.EstimatedTotal-e.Elapsed, 0)
}

func (e RunningJobEstimate) effectiveRemaining() time.Duration {
	total := e.EstimatedTotal
	if total <= 0 {
		total = defaultEstimatedJobDuration
	}
	return max(total-max(e.Elapsed, 0), 0)
}

// PendingJob 是待评估扩容的排队任务快照。
type PendingJob struct {
	ID                      int64
	RepoID                  int64
	RunID                   int64
	MatrixGroup             string
	Priority                int
	PreemptedCount          int
	CreatedAt               time.Time
	QueuedAt                time.Time
	EstimatedDuration       time.Duration
	EstimatedDurationBySpec map[string]time.Duration
	RepoPlatformDuration    time.Duration
	Req                     scheduler.Requirements
}

func (j PendingJob) estimateDurationFor(machineSpec string) time.Duration {
	if machineSpec != "" && len(j.EstimatedDurationBySpec) > 0 {
		if d := j.EstimatedDurationBySpec[machineSpec]; d > 0 {
			return d
		}
	}
	if j.EstimatedDuration > 0 {
		return j.EstimatedDuration
	}
	if j.RepoPlatformDuration > 0 {
		return j.RepoPlatformDuration
	}
	return defaultEstimatedJobDuration
}

// PlanInput 是纯函数扩容规划器的完整输入。
type PlanInput struct {
	GlobalEnabled      bool
	GlobalMaxInstances int
	Now                time.Time
	Policy             ScalePolicy
	Providers          []ProviderSnapshot
	Templates          []TemplateSnapshot
	InFlightInstances  []InstanceSnapshot
	Runners            []RunnerSnapshot
	RunningJobs        []RunningJobEstimate
	PendingJobs        []PendingJob
	WarmCacheDisks     []WarmCacheDiskSnapshot
	RepoRunning        map[int64]int
	RepoMaxConcurrency map[int64]int
	MatrixRunning      map[MatrixKey]int
	MatrixMaxParallel  map[MatrixKey]int
}

// ScaleAction 是规划器输出的一条按模板扩容指令。
type ScaleAction struct {
	ProviderID         int64
	TemplateID         int64
	Count              int
	TriggerReason      string
	JobIDs             []int64
	DecisionKind       string
	DecisionReason     string
	ParallelCount      int
	IncrementalCostUSD float64
	SavedSeconds       float64
}

// PlanOutput 是规划器的输出结果：扩容指令列表、未触发扩容任务的解释原因与批次决策指标。
type PlanOutput struct {
	Actions                  []ScaleAction
	JobReasons               map[int64]string
	UncoveredJobs            int
	SerialReuseCount         int
	SerialReuseJobIDs        []int64
	ParallelLaunchCount      int
	TotalIncrementalCostUSD  float64
	TotalSavedSeconds        float64
	EstimatedMakespanSeconds float64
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
	runner      *scheduler.NativeRunner
	machineSpec string
}

type onlinePlacement struct {
	maxDuration time.Duration
	runIDs      map[int64]bool
	placed      int
}

type planState struct {
	profile          ScalePolicyProfile
	globalMax        int
	globalUsed       int
	provByID         map[int64]ProviderSnapshot
	provUsed         map[int64]int
	tplUsed          map[int64]int
	repoRunning      map[int64]int
	repoMax          map[int64]int
	matrixRunning    map[MatrixKey]int
	matrixMax        map[MatrixKey]int
	warmDisks        []WarmCacheDiskSnapshot
	warmDiskUsed     []bool
	tplWarmRemaining map[int64]int
}

type timelineRunnerKind uint8

const (
	timelinePermanent timelineRunnerKind = iota
	timelineOnlineEphemeral
	timelineInFlight
	timelinePlanned
)

type timelineRunner struct {
	key              int64
	kind             timelineRunnerKind
	emptyRunner      *scheduler.NativeRunner
	firstWaveRunner  *scheduler.NativeRunner
	firstWaveReadyAt time.Duration
	availableAt      time.Duration
	bootDuration     time.Duration
	machineSpec      string
	costSpec         *InstanceCostSpec
	baseRuntimeSec   int64
	fastIdle         time.Duration
	spotPreemptRate  float64
	runIDs           map[int64]bool
}

func (tr *timelineRunner) addRunID(runID int64) {
	if runID <= 0 {
		return
	}
	if tr.runIDs == nil {
		tr.runIDs = map[int64]bool{}
	}
	tr.runIDs[runID] = true
}

func (tr *timelineRunner) spotRetryOverhead(execDur time.Duration) (time.Duration, float64) {
	if tr.costSpec == nil {
		return 0, 0
	}
	return computeSpotRetryOverhead(*tr.costSpec, tr.spotPreemptRate, tr.bootDuration, execDur)
}

func (tr *timelineRunner) expectedExecTime(job PendingJob) time.Duration {
	dur := job.estimateDurationFor(tr.machineSpec)
	retryTime, _ := tr.spotRetryOverhead(dur)
	return dur + retryTime
}

func (tr *timelineRunner) marginalCostUSD(addedExec time.Duration) float64 {
	if tr.costSpec == nil || addedExec <= 0 {
		return 0
	}
	addedSec := int64(math.Ceil(addedExec.Seconds()))
	if addedSec <= 0 {
		return 0
	}
	before := EstimateInstanceCost(*tr.costSpec, tr.baseRuntimeSec).TotalUSD
	after := EstimateInstanceCost(*tr.costSpec, tr.baseRuntimeSec+addedSec).TotalUSD
	_, retryCost := tr.spotRetryOverhead(addedExec)
	return max(after-before, 0) + retryCost
}

type candidatePlan struct {
	tpl          TemplateSnapshot
	indices      []int
	jobIDs       []int64
	usedCPU      float64
	usedMem      int64
	trigger      string
	excessCPU    float64
	excessMem    int64
	unitCost     float64
	hasWarmDisk  bool
	bootDuration time.Duration
	waveDuration time.Duration
	launchCost   float64
}

type parallelEval struct {
	allow              bool
	batchSaved         time.Duration
	deltaCostUSD       float64
	costPerSavedMinute float64
	earliestAvailable  time.Duration
	reason             string
}

type actionKey struct {
	providerID int64
	templateID int64
	reason     string
}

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
