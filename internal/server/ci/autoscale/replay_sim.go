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

type replayRunningJob struct {
	job            ReplayJob
	runnerID       int64
	startedAt      time.Time
	finishedAt     time.Time
	estimatedTotal time.Duration
}

type replayPendingJob struct {
	job                     ReplayJob
	estimatedDuration       time.Duration
	estimatedDurationBySpec map[string]time.Duration
	repoPlatformDuration    time.Duration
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
	snap := RunnerSnapshot{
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
	if r.ephemeral {
		snap.TemplateID = r.tpl.ID
		snap.MachineSpec = r.tpl.effectiveMachineSpec()
		snap.CreatedAt = r.createdAt
	}
	return snap
}

type replayBatchTrack struct {
	totalJobs     int
	completedJobs int
	firstQueuedAt time.Time
	lastFinishAt  time.Time
}

func replayBatchKey(j ReplayJob) int64 {
	if j.RunID > 0 {
		return j.RunID
	}
	return -j.ID
}

type replaySim struct {
	in          ReplayInput
	scenario    ReplayScenario
	policy      ScalePolicy
	profile     ScalePolicyProfile
	idleTimeout time.Duration
	starveAfter time.Duration
	jobs        []ReplayJob
	nextJobIdx  int
	durEst      durationEstimates
	tplSpecs    []string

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

	launches              int
	coverageLaunches      int
	parallelLaunches      int
	serialReusedJobs      map[int64]bool
	incrementalCostUSD    float64
	estimatedSavedSeconds float64
	totalVMSeconds        int64
	execDur               time.Duration
	totalCostUSD          float64
	queueWaits            []float64
	completions           []float64
	batches               map[int64]*replayBatchTrack
}

func simulateScenario(in ReplayInput, jobs []ReplayJob, durEst durationEstimates, sc ReplayScenario) ReplayScenarioResult {
	policy := sc.Policy
	if policy == "" {
		policy = ScalePolicyBalanced
	}
	idleTimeout := time.Duration(defaultIdleTimeoutSec) * time.Second
	if sc.FastIdleSeconds > 0 {
		idleTimeout = time.Duration(sc.FastIdleSeconds) * time.Second
	}

	sim := newReplaySim(in, jobs, durEst, sc, policy, idleTimeout)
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

func newReplaySim(in ReplayInput, jobs []ReplayJob, durEst durationEstimates, sc ReplayScenario, policy ScalePolicy, idleTimeout time.Duration) *replaySim {
	providers := make([]ProviderSnapshot, len(in.Providers))
	enabledProv := make(map[int64]bool, len(in.Providers))
	for i, p := range in.Providers {
		p.ActiveInstances = 0
		providers[i] = p
		enabledProv[p.ID] = p.Enabled
	}
	templates := make([]TemplateSnapshot, len(in.Templates))
	tplByID := make(map[int64]TemplateSnapshot, len(in.Templates))
	tplSpecs := make([]string, 0, len(in.Templates))
	seenSpec := make(map[string]struct{}, len(in.Templates))
	for i, t := range in.Templates {
		t.ActiveInstances = 0
		t.CooldownUntil = nil
		if sc.FastIdleSeconds > 0 {
			t.FastIdleTimeout = idleTimeout
		}
		templates[i] = t
		tplByID[t.ID] = t
		if sp := t.effectiveMachineSpec(); sp != "" {
			if _, ok := seenSpec[sp]; !ok {
				seenSpec[sp] = struct{}{}
				tplSpecs = append(tplSpecs, sp)
			}
		}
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
	batches := make(map[int64]*replayBatchTrack)
	for _, j := range jobs {
		if j.MatrixGroup != "" && j.MatrixMaxParallel > 0 {
			matrixMax[MatrixKey{RunID: j.RunID, Group: j.MatrixGroup}] = j.MatrixMaxParallel
		}
		bk := replayBatchKey(j)
		bt, ok := batches[bk]
		if !ok {
			bt = &replayBatchTrack{firstQueuedAt: j.QueuedAt}
			batches[bk] = bt
		}
		bt.totalJobs++
		if j.QueuedAt.Before(bt.firstQueuedAt) {
			bt.firstQueuedAt = j.QueuedAt
		}
	}

	profile := policy.Profile()
	return &replaySim{
		in:               in,
		scenario:         sc,
		policy:           policy,
		profile:          profile,
		idleTimeout:      idleTimeout,
		starveAfter:      computeStarvationThreshold(templates, profile),
		jobs:             jobs,
		durEst:           durEst,
		tplSpecs:         tplSpecs,
		providers:        providers,
		templates:        templates,
		tplByID:          tplByID,
		enabledProv:      enabledProv,
		runners:          runners,
		repoRunning:      map[int64]int{},
		matrixRunning:    map[MatrixKey]int{},
		matrixMax:        matrixMax,
		nextInstID:       1,
		nextRunnerID:     maxRunnerID + 1,
		serialReusedJobs: map[int64]bool{},
		batches:          batches,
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
			if bt := s.batches[replayBatchKey(rj.job)]; bt != nil {
				bt.completedJobs++
				if bt.lastFinishAt.IsZero() || rj.finishedAt.After(bt.lastFinishAt) {
					bt.lastFinishAt = rj.finishedAt
				}
			}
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
		k := replayJobDurationKey(j)
		s.pending = append(s.pending, replayPendingJob{
			job:                     j,
			estimatedDuration:       replayJobEstimatedDuration(j, s.durEst, ""),
			estimatedDurationBySpec: s.durEst.specMapForJob(k, s.tplSpecs),
			repoPlatformDuration:    s.durEst.byRepoPlatform[repoPlatformKey{repoID: j.RepoID, platform: j.Req.Platform}],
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
		machineSpec := ""
		if best.ephemeral {
			machineSpec = best.tpl.effectiveMachineSpec()
		}
		rj := &replayRunningJob{
			job:            pj.job,
			runnerID:       best.id,
			startedAt:      now,
			finishedAt:     now.Add(dur),
			estimatedTotal: replayJobEstimatedDuration(pj.job, s.durEst, machineSpec),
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
	for _, jobID := range planOut.SerialReuseJobIDs {
		s.serialReusedJobs[jobID] = true
	}
	s.parallelLaunches += planOut.ParallelLaunchCount
	s.incrementalCostUSD += planOut.TotalIncrementalCostUSD
	s.estimatedSavedSeconds += planOut.TotalSavedSeconds
	for _, act := range planOut.Actions {
		for _, jobID := range act.JobIDs {
			delete(s.serialReusedJobs, jobID)
		}
		tpl, ok := s.tplByID[act.TemplateID]
		if !ok {
			continue
		}
		s.coverageLaunches += act.Count - act.ParallelCount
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
			ID:            b.instID,
			ProviderID:    b.providerID,
			TemplateID:    b.tpl.ID,
			State:         InstanceBooting,
			CreatedAt:     b.createdAt,
			EstimatedBoot: b.readyAt.Sub(b.createdAt),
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
				RunID:          rj.job.RunID,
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
			ID:                      pj.job.ID,
			RepoID:                  pj.job.RepoID,
			RunID:                   pj.job.RunID,
			MatrixGroup:             pj.job.MatrixGroup,
			Priority:                pj.job.Priority,
			CreatedAt:               pj.job.QueuedAt,
			QueuedAt:                pj.job.QueuedAt,
			EstimatedDuration:       pj.estimatedDuration,
			EstimatedDurationBySpec: pj.estimatedDurationBySpec,
			RepoPlatformDuration:    pj.repoPlatformDuration,
			Req:                     pj.job.Req,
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
		WarmCacheDisks:     s.in.WarmCacheDisks,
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
		if s.starveAfter > 0 {
			for _, pj := range s.pending {
				consider(pj.job.QueuedAt.Add(s.starveAfter))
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

	batchCompletions := make([]float64, 0, len(s.batches))
	for _, bt := range s.batches {
		if bt.totalJobs > 0 && bt.completedJobs == bt.totalJobs && !bt.lastFinishAt.IsZero() {
			batchCompletions = append(batchCompletions, max(bt.lastFinishAt.Sub(bt.firstQueuedAt).Seconds(), 0))
		}
	}
	slices.Sort(batchCompletions)

	uncovered := len(s.pending)
	serialReuses := len(s.serialReusedJobs)
	summary := fmt.Sprintf("覆盖扩容 %d 次，并行加速 %d 次（增量 $%.4f，预计省时 %.0fs），串行复用 %d 次，未覆盖 %d 个任务",
		s.coverageLaunches, s.parallelLaunches, s.incrementalCostUSD, s.estimatedSavedSeconds, serialReuses, uncovered)

	return ReplayScenarioResult{
		Policy:                s.policy,
		FastIdleSeconds:       s.scenario.FastIdleSeconds,
		JobsTotal:             len(s.jobs),
		Launches:              s.launches,
		TotalVMSeconds:        s.totalVMSeconds,
		ExecSeconds:           execSec,
		UtilizationPct:        utilPct,
		EstimatedCostUSD:      s.totalCostUSD,
		QueueWaitP50Sec:       percentileSorted(s.queueWaits, 0.50),
		QueueWaitP95Sec:       percentileSorted(s.queueWaits, 0.95),
		CompletionP50Sec:      percentileSorted(s.completions, 0.50),
		CompletionP95Sec:      percentileSorted(s.completions, 0.95),
		UncoveredJobs:         uncovered,
		BatchCompletionP50Sec: percentileSorted(batchCompletions, 0.50),
		BatchCompletionP95Sec: percentileSorted(batchCompletions, 0.95),
		ParallelLaunches:      s.parallelLaunches,
		SerialReuses:          serialReuses,
		IncrementalCostUSD:    s.incrementalCostUSD,
		EstimatedSavedSeconds: s.estimatedSavedSeconds,
		DecisionSummary:       summary,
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
