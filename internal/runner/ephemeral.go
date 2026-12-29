package runner

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	defaultEphemeralIdleTimeout      = 10 * time.Minute
	defaultEphemeralFirstIdleTimeout = 5 * time.Minute
	defaultEphemeralMaxLifetime      = 6 * time.Hour

	retireReasonIdle         = "idle"
	retireReasonFirstIdle    = "first_idle"
	retireReasonPreempted    = "preempted"
	retireReasonMaxLifetime  = "max_lifetime"
	retireReasonDisconnected = "disconnected"

	ephemeralRetireTimeout = 5 * time.Second
	preemptFlushTimeout    = 15 * time.Second
	poweroffCommandTimeout = 10 * time.Second
)

// EphemeralOptions 配置弹性临时 Runner 的生命周期参数。
type EphemeralOptions struct {
	Enabled          bool
	IdleTimeout      time.Duration
	FirstIdleTimeout time.Duration
	MaxLifetime      time.Duration
	CloudMetadata    string
	PreemptURL       string
	PoweroffOnExit   bool
	PoweroffFn       func() error
}

func (o EphemeralOptions) normalize() EphemeralOptions {
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = defaultEphemeralIdleTimeout
	}
	if o.FirstIdleTimeout <= 0 {
		o.FirstIdleTimeout = defaultEphemeralFirstIdleTimeout
	}
	if o.MaxLifetime <= 0 {
		o.MaxLifetime = defaultEphemeralMaxLifetime
	}
	o.CloudMetadata = strings.ToLower(strings.TrimSpace(o.CloudMetadata))
	if o.PreemptURL == "" {
		o.PreemptURL = defaultGCPPreemptURL
	}
	if o.PoweroffFn == nil {
		o.PoweroffFn = poweroffSystem
	}
	return o
}

// SetEphemeral 配置弹性临时 Runner 选项；启用后强制关闭自升级。
func (r *Runner) SetEphemeral(opts EphemeralOptions) {
	r.ephemeral = opts
	if opts.Enabled {
		disabled := false
		r.cfg.Upgrade = &disabled
		if r.up != nil {
			r.up = runnerkit.NewUpgrader(r.cfg.home(), false, r.log, runnerkit.UpgraderOptions{})
		}
	}
}

// RunEphemeral 以弹性临时模式运行 Runner。
func (r *Runner) RunEphemeral(ctx context.Context, opts EphemeralOptions) error {
	opts.Enabled = true
	r.SetEphemeral(opts)
	return r.Run(ctx)
}

type ephemeralAction int

const (
	ephemeralContinue ephemeralAction = iota
	ephemeralRetireNow
	ephemeralDrain
	ephemeralPreempt
)

type ephemeralState struct {
	r         *Runner
	opts      EphemeralOptions
	startTime time.Time

	mu                sync.Mutex
	disconnectedSince time.Time

	idleCh       chan struct{}
	preemptCh    chan struct{}
	preemptOnce  sync.Once
	preempted    atomic.Bool
	cancelWatch  context.CancelFunc
	watchDone    chan struct{}
	poweroffOnce sync.Once
}

func (r *Runner) newEphemeralState(now time.Time) *ephemeralState {
	if !r.ephemeral.Enabled {
		return nil
	}
	return &ephemeralState{
		r:         r,
		opts:      r.ephemeral.normalize(),
		startTime: now,
		idleCh:    make(chan struct{}, 1),
		preemptCh: make(chan struct{}),
	}
}

func (e *ephemeralState) startWatch(ctx context.Context, cancelLoop context.CancelFunc, cancelJobs context.CancelCauseFunc) {
	if e == nil || e.opts.CloudMetadata != "gcp" {
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	e.cancelWatch = cancel
	e.watchDone = make(chan struct{})
	watcher := newGCPPreemptWatcher(e.opts.PreemptURL, e.r.preemptRetryInterval, e.r.log)
	go func() {
		defer close(e.watchDone)
		if watcher.watch(watchCtx) {
			e.preemptOnce.Do(func() {
				e.preempted.Store(true)
				close(e.preemptCh)
				cancelJobs(errPreempted)
				cancelLoop()
			})
		}
	}()
}

func (e *ephemeralState) stopWatch() {
	if e == nil || e.cancelWatch == nil {
		return
	}
	e.cancelWatch()
	<-e.watchDone
}

func (e *ephemeralState) notifyIdle() {
	if e == nil {
		return
	}
	select {
	case e.idleCh <- struct{}{}:
	default:
	}
}

func (e *ephemeralState) isPreempted() bool {
	return e != nil && e.preempted.Load()
}

func (e *ephemeralState) markConnected() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.disconnectedSince = time.Time{}
	e.mu.Unlock()
}

func (e *ephemeralState) markDisconnected(now time.Time) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.disconnectedSince.IsZero() {
		e.disconnectedSince = now
	}
	e.mu.Unlock()
}

func (e *ephemeralState) disconnectedAt() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.disconnectedSince
}

func (e *ephemeralState) checkLoop(now time.Time) (ephemeralAction, string) {
	if e == nil {
		return ephemeralContinue, ""
	}
	if e.preempted.Load() {
		return ephemeralPreempt, retireReasonPreempted
	}
	running, jobsHandled, idleSince := e.r.ephemeralSnapshot()
	if now.Sub(e.startTime) >= e.opts.MaxLifetime {
		if running == 0 {
			return ephemeralRetireNow, retireReasonMaxLifetime
		}
		return ephemeralDrain, retireReasonMaxLifetime
	}
	if running == 0 {
		if disc := e.disconnectedAt(); !disc.IsZero() && now.Sub(disc) >= e.opts.IdleTimeout {
			return ephemeralRetireNow, retireReasonDisconnected
		}
		if jobsHandled == 0 && now.Sub(idleSince) >= e.opts.FirstIdleTimeout {
			return ephemeralRetireNow, retireReasonFirstIdle
		}
		if jobsHandled > 0 && now.Sub(idleSince) >= e.opts.IdleTimeout {
			return ephemeralRetireNow, retireReasonIdle
		}
	}
	return ephemeralContinue, ""
}

func (e *ephemeralState) nextDeadline() (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	dl := e.startTime.Add(e.opts.MaxLifetime)
	running, jobsHandled, idleSince := e.r.ephemeralSnapshot()
	if running == 0 {
		var idleDL time.Time
		if jobsHandled == 0 {
			idleDL = idleSince.Add(e.opts.FirstIdleTimeout)
		} else {
			idleDL = idleSince.Add(e.opts.IdleTimeout)
		}
		if idleDL.Before(dl) {
			dl = idleDL
		}
		if disc := e.disconnectedAt(); !disc.IsZero() {
			discDL := disc.Add(e.opts.IdleTimeout)
			if discDL.Before(dl) {
				dl = discDL
			}
		}
	}
	return dl, true
}

func (e *ephemeralState) remainingAcquire(maxDL time.Time) time.Duration {
	now := time.Now()
	dl := maxDL
	if epDL, ok := e.nextDeadline(); ok && epDL.Before(dl) {
		dl = epDL
	}
	return max(dl.Sub(now), 0)
}

func (e *ephemeralState) acquireWaitSeconds(now time.Time) int32 {
	if e == nil {
		return runnerkit.AcquireWaitSeconds
	}
	dl, ok := e.nextDeadline()
	if !ok {
		return runnerkit.AcquireWaitSeconds
	}
	rem := dl.Sub(now)
	if rem <= 0 {
		return 1
	}
	if secs := int32(math.Ceil(rem.Seconds())); secs < runnerkit.AcquireWaitSeconds {
		return max(secs, 1)
	}
	return runnerkit.AcquireWaitSeconds
}

func (e *ephemeralState) acquireContext(loopCtx context.Context) (context.Context, func(), *atomic.Bool) {
	hit := &atomic.Bool{}
	if e == nil {
		actx, cancel := context.WithTimeout(loopCtx, acquireTimeout)
		return actx, cancel, hit
	}
	now := time.Now()
	running, _, _ := e.r.ephemeralSnapshot()
	dl, hasEpDeadline := e.nextDeadline()
	maxDL := now.Add(acquireTimeout)
	if running == 0 {
		if hasEpDeadline && !dl.After(maxDL) {
			actx, cancel := context.WithDeadline(loopCtx, dl)
			return actx, func() {
				if errors.Is(actx.Err(), context.DeadlineExceeded) {
					hit.Store(true)
				}
				cancel()
			}, hit
		}
		actx, cancel := context.WithTimeout(loopCtx, acquireTimeout)
		return actx, cancel, hit
	}
	actx, cancelCtx := context.WithCancel(loopCtx)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(e.remainingAcquire(maxDL))
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-actx.Done():
				return
			case <-e.idleCh:
				timer.Reset(e.remainingAcquire(maxDL))
			case <-timer.C:
				if act, _ := e.checkLoop(time.Now()); act != ephemeralContinue {
					hit.Store(true)
				}
				cancelCtx()
				return
			}
		}
	}()
	return actx, func() {
		close(stop)
		cancelCtx()
		<-done
	}, hit
}

func (e *ephemeralState) sleepBackoff(ctx context.Context, backoff time.Duration) {
	d := backoff
	if e != nil {
		if dl, ok := e.nextDeadline(); ok {
			d = min(d, max(time.Until(dl), 0))
		}
	}
	if d <= 0 {
		return
	}
	runnerkit.SleepCtx(ctx, d)
}

func (e *ephemeralState) flushTimeout() time.Duration {
	if e != nil && e.r.preemptFlush > 0 {
		return e.r.preemptFlush
	}
	return preemptFlushTimeout
}

func (e *ephemeralState) retire(ctx context.Context, reason string) {
	if e == nil || reason == "" || reason == retireReasonDisconnected {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ephemeralRetireTimeout)
	defer cancel()
	if err := e.r.c.Retire(rctx, reason); err != nil {
		e.r.log.Warn("上报退役失败，继续退出", "reason", reason, "err", err)
		return
	}
	e.r.log.Info("已向 Server 报告退役", "reason", reason)
}

func (e *ephemeralState) poweroff() {
	if e == nil || !e.opts.PoweroffOnExit {
		return
	}
	e.poweroffOnce.Do(func() {
		e.r.log.Info("弹性临时 Runner 退出，触发关机")
		if err := e.opts.PoweroffFn(); err != nil {
			e.r.log.Error("触发关机失败", "err", err)
		}
	})
}

func (r *Runner) ephemeralSnapshot() (running, jobsHandled int, idleSince time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.running), r.jobsHandled, r.idleSince
}

func (r *Runner) authenticateOnStart(ctx, loopCtx context.Context, ep *ephemeralState) (exited bool, err error) {
	if ep == nil {
		return false, runnerkit.AuthenticateTrial(ctx, r.c, r.up, r.log.Warn)
	}
	backoff := runnerkit.AcquireBackoffMin
	for {
		if act, reason := ep.checkLoop(time.Now()); act != ephemeralContinue {
			ep.retire(ctx, reason)
			return true, nil
		}
		actx, cancel, _ := ep.acquireContext(loopCtx)
		_, aerr := r.c.Authenticate(actx)
		cancel()
		if aerr == nil {
			ep.markConnected()
			return false, nil
		}
		if errors.Is(aerr, runnerkit.ErrRevoked) || ctx.Err() != nil {
			return false, aerr
		}
		if ep.isPreempted() {
			ep.retire(ctx, retireReasonPreempted)
			return true, nil
		}
		ep.markDisconnected(time.Now())
		if act, reason := ep.checkLoop(time.Now()); act != ephemeralContinue {
			ep.retire(ctx, reason)
			return true, nil
		}
		r.log.Warn("连接 Server 认证失败，稍后重试", "err", aerr)
		ep.sleepBackoff(loopCtx, backoff)
		backoff = min(backoff*2, runnerkit.AcquireBackoffMax)
	}
}

func (r *Runner) finishRun(ctx context.Context, ep *ephemeralState, cancelJobs context.CancelCauseFunc, wg *sync.WaitGroup, action ephemeralAction, reason string) {
	if ep == nil {
		r.waitRunning(wg)
		return
	}
	if action == ephemeralPreempt || ep.isPreempted() {
		r.log.Warn("收到云厂商抢占通知，立即中止正在执行的任务并退役")
		cancelJobs(errPreempted)
		r.waitRunningWithTimeout(wg, ep.flushTimeout())
		ep.retire(ctx, retireReasonPreempted)
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.waitRunning(wg)
	}()
	select {
	case <-done:
		if reason == retireReasonDisconnected {
			r.log.Warn("持续无法连接 Server 达到空闲上限，主动退出以防止实例残留")
			return
		}
		ep.retire(ctx, reason)
	case <-ep.preemptCh:
		r.log.Warn("排空期间收到云厂商抢占通知，立即中止正在执行的任务并退役")
		cancelJobs(errPreempted)
		timer := time.NewTimer(ep.flushTimeout())
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			r.log.Warn("等待被抢占任务提交结果超时，继续退役", "timeout", ep.flushTimeout())
		}
		ep.retire(ctx, retireReasonPreempted)
	}
}

func (r *Runner) waitRunning(wg *sync.WaitGroup) {
	r.mu.Lock()
	n := len(r.running)
	r.mu.Unlock()
	if n > 0 {
		r.log.Info("等待正在执行的任务结束", "jobs", n)
	}
	wg.Wait()
}

func (r *Runner) waitRunningWithTimeout(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		r.log.Warn("等待被抢占任务提交结果超时，继续退役", "timeout", timeout)
	}
}
