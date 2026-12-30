package autoscale

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
)

const defaultReplayWindow = 7 * 24 * time.Hour

// ReplayJob 表示离线回放时间线上的一条历史常规任务记录。
type ReplayJob struct {
	ID                int64
	RepoID            int64
	RunID             int64
	Workflow          string
	JobName           string
	MachineSpec       string
	QueuedAt          time.Time
	Duration          time.Duration
	Req               scheduler.Requirements
	MatrixGroup       string
	MatrixMaxParallel int
	Priority          int
}

// ReplayScenario 表示离线回放待对比的一组扩容策略与空队列快速回收参数。
type ReplayScenario struct {
	Policy          ScalePolicy
	FastIdleSeconds int
}

// ReplayInput 是离线历史负载回放引擎的纯函数输入。
type ReplayInput struct {
	WindowStart        time.Time
	WindowEnd          time.Time
	Templates          []TemplateSnapshot
	Providers          []ProviderSnapshot
	PermanentRunners   []RunnerSnapshot
	WarmCacheDisks     []WarmCacheDiskSnapshot
	Jobs               []ReplayJob
	RepoMaxConcurrency map[int64]int
	Scenarios          []ReplayScenario
	GlobalMaxInstances int
}

// ReplayScenarioResult 是单个策略组合在历史负载上的回放指标汇总。
type ReplayScenarioResult struct {
	Policy                ScalePolicy
	FastIdleSeconds       int
	JobsTotal             int
	Launches              int
	TotalVMSeconds        int64
	ExecSeconds           int64
	UtilizationPct        float64
	EstimatedCostUSD      float64
	QueueWaitP50Sec       float64
	QueueWaitP95Sec       float64
	CompletionP50Sec      float64
	CompletionP95Sec      float64
	UncoveredJobs         int
	BatchCompletionP50Sec float64
	BatchCompletionP95Sec float64
	ParallelLaunches      int
	SerialReuses          int
	IncrementalCostUSD    float64
	EstimatedSavedSeconds float64
	DecisionSummary       string
}

// ReplayReport 是离线负载回放的完整多场景对比报告。
type ReplayReport struct {
	WindowStart time.Time
	WindowEnd   time.Time
	JobsCount   int
	RunsCount   int
	Results     []ReplayScenarioResult
}

// ReplayWorkload 是从数据库只读加载的历史负载与当前算力基础设施快照。
type ReplayWorkload struct {
	WindowStart        time.Time
	WindowEnd          time.Time
	Providers          []ProviderSnapshot
	Templates          []TemplateSnapshot
	PermanentRunners   []RunnerSnapshot
	WarmCacheDisks     []WarmCacheDiskSnapshot
	Jobs               []ReplayJob
	RepoMaxConcurrency map[int64]int
}

// ToInput 将加载的历史负载与指定场景组合封装为离线回放输入。
func (w ReplayWorkload) ToInput(scenarios []ReplayScenario, globalMaxInstances int) ReplayInput {
	return ReplayInput{
		WindowStart:        w.WindowStart,
		WindowEnd:          w.WindowEnd,
		Templates:          w.Templates,
		Providers:          w.Providers,
		PermanentRunners:   w.PermanentRunners,
		WarmCacheDisks:     w.WarmCacheDisks,
		Jobs:               w.Jobs,
		RepoMaxConcurrency: w.RepoMaxConcurrency,
		Scenarios:          scenarios,
		GlobalMaxInstances: globalMaxInstances,
	}
}

func (t TemplateSnapshot) costSpec() InstanceCostSpec {
	minBill := t.MinBillingSeconds
	if minBill <= 0 {
		minBill = DefaultMinBillingSeconds
	}
	return InstanceCostSpec{
		HourlyCostUSD:             t.HourlyCostUSD,
		CPU:                       t.CPU,
		BootDiskSizeGB:            t.BootDiskSizeGB,
		OSLicensePerVCPUHourlyUSD: t.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          t.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      t.EphemeralIPHourlyUSD,
		MinBillingSeconds:         minBill,
	}
}

// SimulateReplay 按离散事件驱动离线回放历史负载，确定性输出各策略组合的成本、利用率、未覆盖任务数与排队/完成延迟对比。
func SimulateReplay(in ReplayInput) ReplayReport {
	jobs := sortReplayJobs(in.Jobs)
	report := ReplayReport{
		WindowStart: in.WindowStart,
		WindowEnd:   in.WindowEnd,
		JobsCount:   len(jobs),
		RunsCount:   countUniqueRuns(jobs),
		Results:     make([]ReplayScenarioResult, 0, len(in.Scenarios)),
	}
	durEst := buildReplayDurationEstimates(jobs)
	for _, sc := range in.Scenarios {
		report.Results = append(report.Results, simulateScenario(in, jobs, durEst, sc))
	}
	return report
}

func sortReplayJobs(in []ReplayJob) []ReplayJob {
	jobs := slices.Clone(in)
	slices.SortFunc(jobs, func(a, b ReplayJob) int {
		if !a.QueuedAt.Equal(b.QueuedAt) {
			if a.QueuedAt.Before(b.QueuedAt) {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return jobs
}

func countUniqueRuns(jobs []ReplayJob) int {
	runs := make(map[int64]struct{}, len(jobs))
	for _, j := range jobs {
		if j.RunID > 0 {
			runs[j.RunID] = struct{}{}
		}
	}
	return len(runs)
}

func buildReplayDurationEstimates(jobs []ReplayJob) durationEstimates {
	bySpecRaw := map[jobDurationSpecKey][]float64{}
	byJobRaw := map[jobDurationKey][]float64{}
	byRPRaw := map[repoPlatformKey][]float64{}
	for _, j := range jobs {
		if j.Duration <= 0 {
			continue
		}
		sec := j.Duration.Seconds()
		rp := repoPlatformKey{repoID: j.RepoID, platform: j.Req.Platform}
		byRPRaw[rp] = append(byRPRaw[rp], sec)
		if j.Workflow == "" && j.JobName == "" {
			continue
		}
		jk := jobDurationKey{
			repoID:   j.RepoID,
			workflow: j.Workflow,
			jobName:  j.JobName,
			platform: j.Req.Platform,
		}
		byJobRaw[jk] = append(byJobRaw[jk], sec)
		if ms := strings.TrimSpace(j.MachineSpec); ms != "" {
			sk := jobDurationSpecKey{
				repoID:      j.RepoID,
				workflow:    j.Workflow,
				jobName:     j.JobName,
				platform:    j.Req.Platform,
				machineSpec: ms,
			}
			bySpecRaw[sk] = append(bySpecRaw[sk], sec)
		}
	}

	est := durationEstimates{
		bySpec:         make(map[jobDurationSpecKey]time.Duration, len(bySpecRaw)),
		byJob:          make(map[jobDurationKey]time.Duration, len(byJobRaw)),
		byRepoPlatform: make(map[repoPlatformKey]time.Duration, len(byRPRaw)),
	}
	for k, vals := range bySpecRaw {
		if len(vals) < machineSpecMinSamples {
			continue
		}
		slices.Sort(vals)
		est.bySpec[k] = time.Duration(percentileSorted(vals, 0.5) * float64(time.Second))
	}
	for k, vals := range byJobRaw {
		slices.Sort(vals)
		est.byJob[k] = time.Duration(percentileSorted(vals, 0.5) * float64(time.Second))
	}
	for k, vals := range byRPRaw {
		slices.Sort(vals)
		est.byRepoPlatform[k] = time.Duration(percentileSorted(vals, 0.5) * float64(time.Second))
	}
	return est
}

func replayJobDurationKey(j ReplayJob) jobDurationKey {
	return jobDurationKey{
		repoID:   j.RepoID,
		workflow: j.Workflow,
		jobName:  j.JobName,
		platform: j.Req.Platform,
	}
}

func replayJobEstimatedDuration(j ReplayJob, est durationEstimates, machineSpec string) time.Duration {
	if j.Workflow != "" || j.JobName != "" {
		k := replayJobDurationKey(j)
		if machineSpec != "" {
			sk := jobDurationSpecKey{
				repoID:      k.repoID,
				workflow:    k.workflow,
				jobName:     k.jobName,
				platform:    k.platform,
				machineSpec: machineSpec,
			}
			if d := est.bySpec[sk]; d > 0 {
				return d
			}
		}
		if d := est.byJob[k]; d > 0 {
			return d
		}
	}
	if j.Duration > 0 {
		return j.Duration
	}
	if d := est.byRepoPlatform[repoPlatformKey{repoID: j.RepoID, platform: j.Req.Platform}]; d > 0 {
		return d
	}
	return defaultEstimatedJobDuration
}
