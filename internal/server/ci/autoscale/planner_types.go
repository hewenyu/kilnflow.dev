package autoscale

import (
	"math"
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

// RunnerSnapshot 表示在线 Runner 的静态规格与当前占用状态。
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
	Running     int
}

// MatrixKey 唯一标识一次 run 中的矩阵 job 组。
type MatrixKey struct {
	RunID int64
	Group string
}

// PendingJob 是待评估扩容的排队任务快照。
type PendingJob struct {
	ID                      int64
	RepoID                  int64
	RunID                   int64
	MatrixGroup             string
	Priority                int
	HasDownstream           bool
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
	Providers          []ProviderSnapshot
	Templates          []TemplateSnapshot
	InFlightInstances  []InstanceSnapshot
	Runners            []RunnerSnapshot
	PendingJobs        []PendingJob
	WarmCacheDisks     []WarmCacheDiskSnapshot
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

// PlanOutput 是规划器的输出结果：扩容指令列表、未触发扩容任务的解释原因与未覆盖计数。
type PlanOutput struct {
	Actions       []ScaleAction
	JobReasons    map[int64]string
	UncoveredJobs int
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
	runner *scheduler.NativeRunner
}

type inFlightSlot struct {
	id       int64
	runner   *scheduler.NativeRunner
	readyIn  time.Duration
	assigned bool
}

type planState struct {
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

type candidatePlan struct {
	tpl          TemplateSnapshot
	trigger      string
	excessCPU    float64
	excessMem    int64
	unitCost     float64
	hasWarmDisk  bool
	bootDuration time.Duration
	launchCost   float64
}

type actionKey struct {
	providerID int64
	templateID int64
	reason     string
}
