package autoscale

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const defaultReplayWindow = 7 * 24 * time.Hour

// ReplayJob 表示离线回放时间线上的一条历史常规任务记录。
type ReplayJob struct {
	ID                int64
	RepoID            int64
	RunID             int64
	Workflow          string
	JobName           string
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
	Jobs               []ReplayJob
	RepoMaxConcurrency map[int64]int
	Scenarios          []ReplayScenario
	GlobalMaxInstances int
}

// ReplayScenarioResult 是单个策略组合在历史负载上的回放指标汇总。
type ReplayScenarioResult struct {
	Policy           ScalePolicy
	FastIdleSeconds  int
	JobsTotal        int
	Launches         int
	TotalVMSeconds   int64
	ExecSeconds      int64
	UtilizationPct   float64
	EstimatedCostUSD float64
	QueueWaitP50Sec  float64
	QueueWaitP95Sec  float64
	CompletionP50Sec float64
	CompletionP95Sec float64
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

// SimulateReplay 按离散事件驱动离线回放历史负载，确定性输出各策略组合的成本、利用率与排队/完成延迟对比。
func SimulateReplay(in ReplayInput) ReplayReport {
	jobs := sortReplayJobs(in.Jobs)
	report := ReplayReport{
		WindowStart: in.WindowStart,
		WindowEnd:   in.WindowEnd,
		JobsCount:   len(jobs),
		RunsCount:   countUniqueRuns(jobs),
		Results:     make([]ReplayScenarioResult, 0, len(in.Scenarios)),
	}
	durMedians := buildReplayDurationMedians(jobs)
	for _, sc := range in.Scenarios {
		report.Results = append(report.Results, simulateScenario(in, jobs, durMedians, sc))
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

func buildReplayDurationMedians(jobs []ReplayJob) map[jobDurationKey]time.Duration {
	grouped := map[jobDurationKey][]float64{}
	for _, j := range jobs {
		if (j.Workflow == "" && j.JobName == "") || j.Duration <= 0 {
			continue
		}
		k := jobDurationKey{
			repoID:   j.RepoID,
			workflow: j.Workflow,
			jobName:  j.JobName,
			platform: j.Req.Platform,
		}
		grouped[k] = append(grouped[k], j.Duration.Seconds())
	}
	medians := make(map[jobDurationKey]time.Duration, len(grouped))
	for k, vals := range grouped {
		slices.Sort(vals)
		medians[k] = time.Duration(percentileSorted(vals, 0.5) * float64(time.Second))
	}
	return medians
}

func replayJobEstimatedDuration(j ReplayJob, medians map[jobDurationKey]time.Duration) time.Duration {
	if j.Workflow != "" || j.JobName != "" {
		k := jobDurationKey{
			repoID:   j.RepoID,
			workflow: j.Workflow,
			jobName:  j.JobName,
			platform: j.Req.Platform,
		}
		if d, ok := medians[k]; ok && d > 0 {
			return d
		}
	}
	return max(j.Duration, 0)
}

type replayRunningJob struct {
	job            ReplayJob
	runnerID       int64
	startedAt      time.Time
	finishedAt     time.Time
	estimatedTotal time.Duration
}

type replayPendingJob struct {
	job               ReplayJob
	estimatedDuration time.Duration
}

type replayBooting struct {
	instID     int64
	runnerID   int64
	providerID int64
	tpl        TemplateSnapshot
	createdAt  time.Time
	readyAt    time.Time
}

type replayRunner struct {
	id          int64
	ephemeral   bool
	providerID  int64
	tpl         TemplateSnapshot
	runner      *scheduler.NativeRunner
	emptyRunner *scheduler.NativeRunner
	createdAt   time.Time
	idleSince   time.Time
	runningJobs []*replayRunningJob
}

func (r *replayRunner) rebuildLedger() {
	r.runner.Used = map[string]store.Resources{}
	r.runner.Running = 0
	r.runner.Exclusive = 0
	for _, rj := range r.runningJobs {
		r.runner.Add(rj.job.Req)
	}
}

func (r *replayRunner) toSnapshot() RunnerSnapshot {
	return RunnerSnapshot{
		ID:         r.id,
		Name:       r.runner.Name,
		Pool:       r.runner.Pool,
		Online:     true,
		Drain:      false,
		Ephemeral:  r.ephemeral,
		Spot:       r.runner.Spot,
		Platforms:  r.runner.Platforms,
		Executors:  r.runner.Executors,
		Cap:        r.runner.Cap,
		LegacyFree: r.runner.LegacyFree,
		Used:       maps.Clone(r.runner.Used),
		Running:    r.runner.Running,
		Exclusive:  r.runner.Exclusive,
	}
}

type replaySim struct {
	in          ReplayInput
	scenario    ReplayScenario
	policy      ScalePolicy
	profile     ScalePolicyProfile
	idleTimeout time.Duration
	jobs        []ReplayJob
	nextJobIdx  int
	durMedians  map[jobDurationKey]time.Duration

	providers     []ProviderSnapshot
	templates     []TemplateSnapshot
	tplByID       map[int64]TemplateSnapshot
	enabledProv   map[int64]bool
	runners       []*replayRunner
	booting       []*replayBooting
	pending       []replayPendingJob
	repoRunning   map[int64]int
	matrixRunning map[MatrixKey]int
	matrixMax     map[MatrixKey]int

	nextInstID   int64
	nextRunnerID int64

	launches       int
	totalVMSeconds int64
	execDur        time.Duration
	totalCostUSD   float64
	queueWaits     []float64
	completions    []float64
}

func simulateScenario(in ReplayInput, jobs []ReplayJob, durMedians map[jobDurationKey]time.Duration, sc ReplayScenario) ReplayScenarioResult {
	policy := sc.Policy
	if policy == "" {
		policy = ScalePolicyBalanced
	}
	idleTimeout := time.Duration(defaultIdleTimeoutSec) * time.Second
	if sc.FastIdleSeconds > 0 {
		idleTimeout = time.Duration(sc.FastIdleSeconds) * time.Second
	}

	sim := newReplaySim(in, jobs, durMedians, sc, policy, idleTimeout)
	if len(jobs) == 0 {
		return sim.result()
	}

	now := jobs[0].QueuedAt
	for {
		sim.activateBooted(now)
		sim.completeFinished(now)
		sim.enqueueArrivals(now)
		for {
			sim.dispatchPending(now)
			if !sim.completeFinished(now) {
				break
			}
		}
		sim.reclaimIdle(now)
		sim.scalePending(now)

		next, ok := sim.nextEventTime(now)
		if !ok {
			sim.reclaimAllRemainingIdle(now)
			break
		}
		now = next
	}
	return sim.result()
}

func newReplaySim(in ReplayInput, jobs []ReplayJob, durMedians map[jobDurationKey]time.Duration, sc ReplayScenario, policy ScalePolicy, idleTimeout time.Duration) *replaySim {
	providers := make([]ProviderSnapshot, len(in.Providers))
	enabledProv := make(map[int64]bool, len(in.Providers))
	for i, p := range in.Providers {
		p.ActiveInstances = 0
		providers[i] = p
		enabledProv[p.ID] = p.Enabled
	}
	templates := make([]TemplateSnapshot, len(in.Templates))
	tplByID := make(map[int64]TemplateSnapshot, len(in.Templates))
	for i, t := range in.Templates {
		t.ActiveInstances = 0
		t.CooldownUntil = nil
		templates[i] = t
		tplByID[t.ID] = t
	}

	var (
		runners     []*replayRunner
		maxRunnerID int64
	)
	for _, r := range in.PermanentRunners {
		if !r.Online || r.Drain || r.Ephemeral {
			continue
		}
		if r.ID > maxRunnerID {
			maxRunnerID = r.ID
		}
		empty := emptyRunnerFromSnapshot(r)
		live := emptyRunnerFromSnapshot(r)
		runners = append(runners, &replayRunner{
			id:          r.ID,
			ephemeral:   false,
			runner:      live,
			emptyRunner: empty,
		})
	}
	slices.SortFunc(runners, func(a, b *replayRunner) int {
		return cmp.Compare(a.id, b.id)
	})

	matrixMax := map[MatrixKey]int{}
	for _, j := range jobs {
		if j.MatrixGroup != "" && j.MatrixMaxParallel > 0 {
			matrixMax[MatrixKey{RunID: j.RunID, Group: j.MatrixGroup}] = j.MatrixMaxParallel
		}
	}

	return &replaySim{
		in:            in,
		scenario:      sc,
		policy:        policy,
		profile:       policy.Profile(),
		idleTimeout:   idleTimeout,
		jobs:          jobs,
		durMedians:    durMedians,
		providers:     providers,
		templates:     templates,
		tplByID:       tplByID,
		enabledProv:   enabledProv,
		runners:       runners,
		repoRunning:   map[int64]int{},
		matrixRunning: map[MatrixKey]int{},
		matrixMax:     matrixMax,
		nextInstID:    1,
		nextRunnerID:  maxRunnerID + 1,
	}
}

func (s *replaySim) activateBooted(now time.Time) {
	kept := s.booting[:0]
	for _, b := range s.booting {
		if b.readyAt.After(now) {
			kept = append(kept, b)
			continue
		}
		nr := templateRunner(b.tpl)
		nr.ID = b.runnerID
		empty := templateRunner(b.tpl)
		empty.ID = b.runnerID
		s.runners = append(s.runners, &replayRunner{
			id:          b.runnerID,
			ephemeral:   true,
			providerID:  b.providerID,
			tpl:         b.tpl,
			runner:      nr,
			emptyRunner: empty,
			createdAt:   b.createdAt,
			idleSince:   now,
		})
	}
	s.booting = kept
}

func (s *replaySim) completeFinished(now time.Time) bool {
	anyCompleted := false
	for _, r := range s.runners {
		if len(r.runningJobs) == 0 {
			continue
		}
		kept := r.runningJobs[:0]
		changed := false
		for _, rj := range r.runningJobs {
			if rj.finishedAt.After(now) {
				kept = append(kept, rj)
				continue
			}
			changed = true
			anyCompleted = true
			s.repoRunning[rj.job.RepoID]--
			if rj.job.MatrixGroup != "" {
				s.matrixRunning[MatrixKey{RunID: rj.job.RunID, Group: rj.job.MatrixGroup}]--
			}
			s.queueWaits = append(s.queueWaits, max(rj.startedAt.Sub(rj.job.QueuedAt).Seconds(), 0))
			s.completions = append(s.completions, max(rj.finishedAt.Sub(rj.job.QueuedAt).Seconds(), 0))
			if r.ephemeral {
				s.execDur += max(rj.job.Duration, 0)
			}
		}
		if changed {
			r.runningJobs = kept
			r.rebuildLedger()
			if r.ephemeral && len(r.runningJobs) == 0 {
				r.idleSince = now
			}
		}
	}
	return anyCompleted
}

func (s *replaySim) enqueueArrivals(now time.Time) {
	for s.nextJobIdx < len(s.jobs) && !s.jobs[s.nextJobIdx].QueuedAt.After(now) {
		j := s.jobs[s.nextJobIdx]
		s.nextJobIdx++
		s.pending = append(s.pending, replayPendingJob{
			job:               j,
			estimatedDuration: replayJobEstimatedDuration(j, s.durMedians),
		})
	}
}

func (s *replaySim) dispatchPending(now time.Time) {
	if len(s.pending) == 0 || len(s.runners) == 0 {
		return
	}
	slices.SortFunc(s.pending, func(a, b replayPendingJob) int {
		if c := cmp.Compare(b.job.Priority, a.job.Priority); c != 0 {
			return c
		}
		if !a.job.QueuedAt.Equal(b.job.QueuedAt) {
			if a.job.QueuedAt.Before(b.job.QueuedAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.job.ID, b.job.ID)
	})

	kept := s.pending[:0]
	for _, pj := range s.pending {
		if s.isConcurrencyBlocked(pj.job) {
			kept = append(kept, pj)
			continue
		}
		best := s.pickOnlineRunner(pj.job.Req)
		if best == nil {
			kept = append(kept, pj)
			continue
		}
		dur := max(pj.job.Duration, 0)
		rj := &replayRunningJob{
			job:            pj.job,
			runnerID:       best.id,
			startedAt:      now,
			finishedAt:     now.Add(dur),
			estimatedTotal: pj.estimatedDuration,
		}
		best.runningJobs = append(best.runningJobs, rj)
		best.runner.Add(pj.job.Req)
		s.repoRunning[pj.job.RepoID]++
		if pj.job.MatrixGroup != "" {
			s.matrixRunning[MatrixKey{RunID: pj.job.RunID, Group: pj.job.MatrixGroup}]++
		}
	}
	s.pending = kept
}

func (s *replaySim) isConcurrencyBlocked(j ReplayJob) bool {
	if maxC := s.in.RepoMaxConcurrency[j.RepoID]; maxC > 0 && s.repoRunning[j.RepoID] >= maxC {
		return true
	}
	if j.MatrixGroup != "" {
		mk := MatrixKey{RunID: j.RunID, Group: j.MatrixGroup}
		if maxP := s.matrixMax[mk]; maxP > 0 && s.matrixRunning[mk] >= maxP {
			return true
		}
	}
	return false
}

func (s *replaySim) pickOnlineRunner(req scheduler.Requirements) *replayRunner {
	var best *replayRunner
	for _, r := range s.runners {
		if !canAcceptNow(r.runner, req) {
			continue
		}
		if best == nil || replayRunnerBetter(r, best, req) {
			best = r
		}
	}
	return best
}

func replayRunnerBetter(a, b *replayRunner, req scheduler.Requirements) bool {
	if scheduler.OutranksNative(a.runner, b.runner, req) {
		return true
	}
	if scheduler.OutranksNative(b.runner, a.runner, req) {
		return false
	}
	return a.id < b.id
}

func hasMatchingPending(emptyRunner *scheduler.NativeRunner, pending []replayPendingJob) bool {
	for _, pj := range pending {
		if canAcceptNow(emptyRunner, pj.job.Req) {
			return true
		}
	}
	return false
}

func (s *replaySim) reclaimIdle(now time.Time) {
	kept := s.runners[:0]
	for _, r := range s.runners {
		if !r.ephemeral || len(r.runningJobs) > 0 {
			kept = append(kept, r)
			continue
		}
		if hasMatchingPending(r.emptyRunner, s.pending) {
			kept = append(kept, r)
			continue
		}
		if now.Sub(r.idleSince) >= s.idleTimeout {
			s.billTerminatedRunner(r, now)
			continue
		}
		kept = append(kept, r)
	}
	s.runners = kept
}

func (s *replaySim) reclaimAllRemainingIdle(now time.Time) {
	kept := s.runners[:0]
	for _, r := range s.runners {
		if !r.ephemeral || len(r.runningJobs) > 0 {
			kept = append(kept, r)
			continue
		}
		end := r.idleSince.Add(s.idleTimeout)
		if end.Before(now) {
			end = now
		}
		s.billTerminatedRunner(r, end)
	}
	s.runners = kept
}

func (s *replaySim) billTerminatedRunner(r *replayRunner, end time.Time) {
	runtimeSec := max(int64(end.Sub(r.createdAt).Seconds()), int64(0))
	s.totalVMSeconds += runtimeSec
	s.totalCostUSD += EstimateInstanceCost(r.tpl.costSpec(), runtimeSec).TotalUSD
}

func (s *replaySim) scalePending(now time.Time) {
	if len(s.pending) == 0 || len(s.templates) == 0 {
		return
	}
	planOut := Plan(s.buildPlanInput(now))
	for _, act := range planOut.Actions {
		tpl, ok := s.tplByID[act.TemplateID]
		if !ok {
			continue
		}
		boot := tpl.effectiveBoot()
		for range act.Count {
			s.booting = append(s.booting, &replayBooting{
				instID:     s.nextInstID,
				runnerID:   s.nextRunnerID,
				providerID: act.ProviderID,
				tpl:        tpl,
				createdAt:  now,
				readyAt:    now.Add(boot),
			})
			s.nextInstID++
			s.nextRunnerID++
			s.launches++
		}
	}
}

func (s *replaySim) buildPlanInput(now time.Time) PlanInput {
	provActive := map[int64]int{}
	tplActive := map[int64]int{}
	inFlight := make([]InstanceSnapshot, 0, len(s.booting))
	for _, b := range s.booting {
		provActive[b.providerID]++
		tplActive[b.tpl.ID]++
		inFlight = append(inFlight, InstanceSnapshot{
			ID:         b.instID,
			ProviderID: b.providerID,
			TemplateID: b.tpl.ID,
			State:      InstanceBooting,
		})
	}
	runnerSnaps := make([]RunnerSnapshot, 0, len(s.runners))
	var runningEsts []RunningJobEstimate
	for _, r := range s.runners {
		if r.ephemeral {
			provActive[r.providerID]++
			tplActive[r.tpl.ID]++
		}
		runnerSnaps = append(runnerSnaps, r.toSnapshot())
		for _, rj := range r.runningJobs {
			runningEsts = append(runningEsts, RunningJobEstimate{
				RunnerID:       rj.runnerID,
				Elapsed:        max(now.Sub(rj.startedAt), 0),
				EstimatedTotal: rj.estimatedTotal,
			})
		}
	}

	providers := slices.Clone(s.providers)
	for i := range providers {
		providers[i].ActiveInstances = provActive[providers[i].ID]
	}
	templates := slices.Clone(s.templates)
	for i := range templates {
		templates[i].ActiveInstances = tplActive[templates[i].ID]
	}

	pending := make([]PendingJob, 0, len(s.pending))
	for _, pj := range s.pending {
		pending = append(pending, PendingJob{
			ID:                pj.job.ID,
			RepoID:            pj.job.RepoID,
			RunID:             pj.job.RunID,
			MatrixGroup:       pj.job.MatrixGroup,
			Priority:          pj.job.Priority,
			CreatedAt:         pj.job.QueuedAt,
			QueuedAt:          pj.job.QueuedAt,
			EstimatedDuration: pj.estimatedDuration,
			Req:               pj.job.Req,
		})
	}

	return PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: s.in.GlobalMaxInstances,
		Now:                now,
		Policy:             s.policy,
		Providers:          providers,
		Templates:          templates,
		InFlightInstances:  inFlight,
		Runners:            runnerSnaps,
		RunningJobs:        runningEsts,
		PendingJobs:        pending,
		RepoRunning:        maps.Clone(s.repoRunning),
		RepoMaxConcurrency: s.in.RepoMaxConcurrency,
		MatrixRunning:      maps.Clone(s.matrixRunning),
		MatrixMaxParallel:  s.matrixMax,
	}
}

func (s *replaySim) nextEventTime(now time.Time) (time.Time, bool) {
	var (
		next time.Time
		has  bool
	)
	consider := func(t time.Time) {
		if !t.After(now) {
			return
		}
		if !has || t.Before(next) {
			next = t
			has = true
		}
	}

	if s.nextJobIdx < len(s.jobs) {
		consider(s.jobs[s.nextJobIdx].QueuedAt)
	}
	for _, b := range s.booting {
		consider(b.readyAt)
	}
	for _, r := range s.runners {
		for _, rj := range r.runningJobs {
			consider(rj.finishedAt)
		}
		if r.ephemeral && len(r.runningJobs) == 0 && !hasMatchingPending(r.emptyRunner, s.pending) {
			consider(r.idleSince.Add(s.idleTimeout))
		}
	}
	if len(s.pending) > 0 {
		for _, t := range s.templates {
			if t.ScaleMode != ScaleModeAuto || !s.enabledProv[t.ProviderID] {
				continue
			}
			grace := effectiveQueueGrace(t, s.profile)
			if grace <= 0 {
				continue
			}
			for _, pj := range s.pending {
				consider(pj.job.QueuedAt.Add(grace))
			}
		}
	}
	return next, has
}

func (s *replaySim) result() ReplayScenarioResult {
	execSec := int64(s.execDur.Seconds())
	var utilPct float64
	if s.totalVMSeconds > 0 {
		utilPct = min(float64(execSec)/float64(s.totalVMSeconds)*100.0, 100.0)
	}
	slices.Sort(s.queueWaits)
	slices.Sort(s.completions)
	return ReplayScenarioResult{
		Policy:           s.policy,
		FastIdleSeconds:  s.scenario.FastIdleSeconds,
		JobsTotal:        len(s.jobs),
		Launches:         s.launches,
		TotalVMSeconds:   s.totalVMSeconds,
		ExecSeconds:      execSec,
		UtilizationPct:   utilPct,
		EstimatedCostUSD: s.totalCostUSD,
		QueueWaitP50Sec:  percentileSorted(s.queueWaits, 0.50),
		QueueWaitP95Sec:  percentileSorted(s.queueWaits, 0.95),
		CompletionP50Sec: percentileSorted(s.completions, 0.50),
		CompletionP95Sec: percentileSorted(s.completions, 0.95),
	}
}

func percentileSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	pos := p * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	frac := pos - float64(lo)
	return sorted[lo] + (sorted[hi]-sorted[lo])*frac
}

// LoadReplayWorkload 只读加载指定时间窗口内的历史常规任务与当前云账号、模板及常驻机快照。
func LoadReplayWorkload(ctx context.Context, conn store.Querier, since, until time.Time) (ReplayWorkload, error) {
	if until.IsZero() {
		until = time.Now().UTC()
	}
	if since.IsZero() {
		since = until.Add(-defaultReplayWindow)
	}
	if !since.Before(until) {
		return ReplayWorkload{}, fmt.Errorf("回放起始时间 (%s) 必须早于结束时间 (%s)", since.Format(time.RFC3339), until.Format(time.RFC3339))
	}

	providers, err := loadReplayProviders(ctx, conn)
	if err != nil {
		return ReplayWorkload{}, err
	}
	templates, err := loadReplayTemplates(ctx, conn)
	if err != nil {
		return ReplayWorkload{}, err
	}
	permanents, err := loadReplayPermanentRunners(ctx, conn)
	if err != nil {
		return ReplayWorkload{}, err
	}
	jobs, repoIDs, err := loadReplayJobs(ctx, conn, since, until)
	if err != nil {
		return ReplayWorkload{}, err
	}
	repoMax, err := loadReplayRepoConcurrency(ctx, conn, repoIDs)
	if err != nil {
		return ReplayWorkload{}, err
	}
	return ReplayWorkload{
		WindowStart:        since,
		WindowEnd:          until,
		Providers:          providers,
		Templates:          templates,
		PermanentRunners:   permanents,
		Jobs:               jobs,
		RepoMaxConcurrency: repoMax,
	}, nil
}

func loadReplayProviders(ctx context.Context, conn store.Querier) ([]ProviderSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT id, name, kind, enabled, max_instances FROM cloud_providers ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放云账号快照：%w", err)
	}
	defer rows.Close()
	var list []ProviderSnapshot
	for rows.Next() {
		var p ProviderSnapshot
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Enabled, &p.MaxInstances); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func loadReplayTemplates(ctx context.Context, conn store.Querier) ([]TemplateSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT id, provider_id, name, pool, scale_mode, platforms, executors,
		cpu, memory_bytes, max_jobs, nominal_capacity, spot, hourly_cost_usd,
		os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd,
		min_billing_seconds, priority, max_instances, queue_grace_seconds, provider_config
		FROM cloud_templates ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放模板快照：%w", err)
	}
	var (
		list   []TemplateSnapshot
		tplIDs []int64
	)
	for rows.Next() {
		var (
			t           TemplateSnapshot
			graceSec    int
			providerCfg json.RawMessage
		)
		if err := rows.Scan(
			&t.ID, &t.ProviderID, &t.Name, &t.Pool, &t.ScaleMode, &t.Platforms, &t.Executors,
			&t.CPU, &t.MemoryBytes, &t.MaxJobs, &t.NominalCapacity, &t.Spot, &t.HourlyCostUSD,
			&t.OSLicensePerVCPUHourlyUSD, &t.DiskGBMonthlyUSD, &t.EphemeralIPHourlyUSD,
			&t.MinBillingSeconds, &t.Priority, &t.MaxInstances, &graceSec, &providerCfg,
		); err != nil {
			rows.Close()
			return nil, err
		}
		t.BootDiskSizeGB = parseTemplateBootDiskSizeGB(providerCfg)
		t.QueueGrace = time.Duration(graceSec) * time.Second
		list = append(list, t)
		tplIDs = append(tplIDs, t.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bootMedians, err := queryTemplateBootMedians(ctx, conn, tplIDs)
	if err != nil {
		return nil, fmt.Errorf("加载回放模板启动耗时：%w", err)
	}
	for i := range list {
		if b := bootMedians[list[i].ID]; b > 0 {
			list[i].EstimatedBoot = b
		} else {
			list[i].EstimatedBoot = defaultEstimatedBoot
		}
	}
	return list, nil
}

func loadReplayPermanentRunners(ctx context.Context, conn store.Querier) ([]RunnerSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.platforms, c.executors, c.capacity, c.capabilities
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		WHERE r.state='active' AND c.archived_at IS NULL AND c.ephemeral=false
		ORDER BY r.id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放常驻机快照：%w", err)
	}
	defer rows.Close()
	var list []RunnerSnapshot
	for rows.Next() {
		var (
			snap    RunnerSnapshot
			capRaw  []byte
			capsRaw []byte
		)
		if err := rows.Scan(&snap.ID, &snap.Name, &snap.Pool, &snap.Drain, &snap.Platforms, &snap.Executors, &capRaw, &capsRaw); err != nil {
			return nil, err
		}
		snap.Online = true
		snap.Ephemeral = false
		snap.Used = map[string]store.Resources{}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				snap.Cap = &rc
			}
		}
		if snap.Cap == nil {
			snap.LegacyFree = scheduler.LegacyFree(capsRaw)
		}
		list = append(list, snap)
	}
	return list, rows.Err()
}

func loadReplayJobs(ctx context.Context, conn store.Querier, since, until time.Time) ([]ReplayJob, []int64, error) {
	rows, err := conn.Query(ctx, `SELECT j.id, r.repo_id, r.id, r.workflow, j.rerun, j.job_name,
		j.platform, j.executor_kind, j.spec, j.effects, j.priority,
		coalesce(j.queued_at, j.created_at) AS queued_at,
		greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec
		FROM jobs j
		JOIN runs r ON r.id=j.run_id
		JOIN LATERAL (
			SELECT started_at, finished_at
			FROM attempts
			WHERE job_id=j.id AND finished_at IS NOT NULL
			ORDER BY (outcome='succeeded') DESC, epoch DESC, id DESC
			LIMIT 1
		) a ON true
		WHERE j.kind='normal'
		  AND coalesce(j.queued_at, j.created_at) >= $1
		  AND coalesce(j.queued_at, j.created_at) < $2
		ORDER BY queued_at ASC, j.priority DESC, j.id ASC`, since, until)
	if err != nil {
		return nil, nil, fmt.Errorf("加载回放历史任务：%w", err)
	}
	defer rows.Close()

	var (
		jobs    []ReplayJob
		repoIDs []int64
		seen    = map[int64]struct{}{}
	)
	for rows.Next() {
		var (
			rj       ReplayJob
			rerun    int
			platform string
			execKind workflow.ExecutorKind
			specRaw  []byte
			effects  bool
			durSec   float64
		)
		if err := rows.Scan(
			&rj.ID, &rj.RepoID, &rj.RunID, &rj.Workflow, &rerun, &rj.JobName,
			&platform, &execKind, &specRaw, &effects, &rj.Priority, &rj.QueuedAt, &durSec,
		); err != nil {
			return nil, nil, err
		}
		var spec workflow.Spec
		if err := json.Unmarshal(specRaw, &spec); err != nil {
			return nil, nil, fmt.Errorf("解析历史任务 %d 的 spec：%w", rj.ID, err)
		}
		rj.Req = scheduler.RequirementsOf(&cistore.Job{
			Platform: platform,
			Executor: execKind,
			Spec:     spec,
			Effects:  effects,
		})
		if spec.MaxParallel > 0 {
			rj.MatrixGroup = matrixGroupKey(rerun, rj.JobName)
			rj.MatrixMaxParallel = spec.MaxParallel
		}
		rj.Duration = time.Duration(durSec * float64(time.Second))
		jobs = append(jobs, rj)
		if _, ok := seen[rj.RepoID]; !ok {
			seen[rj.RepoID] = struct{}{}
			repoIDs = append(repoIDs, rj.RepoID)
		}
	}
	return jobs, repoIDs, rows.Err()
}

func loadReplayRepoConcurrency(ctx context.Context, conn store.Querier, repoIDs []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(repoIDs))
	if len(repoIDs) == 0 {
		return out, nil
	}
	rows, err := conn.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id=ANY($1)`, repoIDs)
	if err != nil {
		return nil, fmt.Errorf("加载回放仓库并发上限：%w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid int64
		var mc int
		if err := rows.Scan(&rid, &mc); err != nil {
			return nil, err
		}
		out[rid] = mc
	}
	return out, rows.Err()
}
