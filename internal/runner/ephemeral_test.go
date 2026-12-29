package runner

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestEphemeralFirstIdleTimeout(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	var poweredOff atomic.Int32
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 120 * time.Millisecond,
		IdleTimeout:      2 * time.Second,
		MaxLifetime:      10 * time.Second,
		PoweroffOnExit:   true,
		PoweroffFn: func() error {
			poweredOff.Add(1)
			return nil
		},
	})

	start := time.Now()
	if err := r.Run(t.Context()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("首次空闲退出耗时异常：%s", elapsed)
	}
	if got := fs.retireReasons(); !slices.Equal(got, []string{"first_idle"}) {
		t.Errorf("retire reasons = %v，期望 [first_idle]", got)
	}
	if poweredOff.Load() != 1 {
		t.Errorf("PoweroffFn 调用 %d 次，期望 1 次", poweredOff.Load())
	}
	if r.cfg.UpgradeEnabled() {
		t.Error("弹性临时模式下应关闭自升级")
	}
}

func TestEphemeralIdleTimeoutAfterJob(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 80 * time.Millisecond,
		IdleTimeout:      300 * time.Millisecond,
		MaxLifetime:      10 * time.Second,
	})
	fs.addJob(hostJob(1, bash("quick", "echo done")))

	start := time.Now()
	if err := r.Run(t.Context()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	elapsed := time.Since(start)
	got := recv(t, fs.completed, "job 完成")
	if got.Outcome != runnerv1.Outcome_OUTCOME_SUCCEEDED {
		t.Fatalf("job outcome = %v，期望 SUCCEEDED", got.Outcome)
	}
	if elapsed < 250*time.Millisecond {
		t.Errorf("已处理过任务却在 FirstIdleTimeout 内提前退出：%s", elapsed)
	}
	if reasons := fs.retireReasons(); !slices.Equal(reasons, []string{"idle"}) {
		t.Errorf("retire reasons = %v，期望 [idle]", reasons)
	}
}

func TestEphemeralMaxLifetimeDrainsRunningJob(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) { c.MaxJobs = 1 })
	r.idlePoll = 20 * time.Millisecond
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 5 * time.Second,
		IdleTimeout:      5 * time.Second,
		MaxLifetime:      250 * time.Millisecond,
	})
	fs.addJob(hostJob(1, bash("work", "sleep 0.5 && echo finished-1")))

	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		time.Sleep(350 * time.Millisecond)
		fs.addJob(hostJob(2, bash("later", "echo should-not-run")))
	}()

	if err := r.Run(t.Context()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	<-jobDone

	completes := fs.completeCalls()
	if len(completes) != 1 || completes[0].Ref.AttemptId != 1 || completes[0].Outcome != runnerv1.Outcome_OUTCOME_SUCCEEDED {
		t.Fatalf("completes = %v，期望仅完成 attempt 1 且成功", completes)
	}
	if reasons := fs.retireReasons(); !slices.Equal(reasons, []string{"max_lifetime"}) {
		t.Errorf("retire reasons = %v，期望 [max_lifetime]", reasons)
	}
}

func TestEphemeralTerminateDirectiveDrainsAndExits(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) { c.MaxJobs = 2 })
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 10 * time.Second,
		IdleTimeout:      10 * time.Second,
		MaxLifetime:      10 * time.Second,
	})

	secondAcquire := acquireSignal(fs, 2)
	fs.addJob(hostJob(1, bash("work", "sleep 0.3 && echo ok")))

	_, errc := startRun(t, r)
	recv(t, secondAcquire, "第二次 Acquire")
	fs.setTerminate()

	if err := recv(t, errc, "Run 返回"); err != nil {
		t.Fatalf("Run = %v", err)
	}
	completes := fs.completeCalls()
	if len(completes) != 1 || completes[0].Ref.AttemptId != 1 || completes[0].Outcome != runnerv1.Outcome_OUTCOME_SUCCEEDED {
		t.Fatalf("completes = %v，期望 attempt 1 正常完成", completes)
	}
	if reasons := fs.retireReasons(); !slices.Equal(reasons, []string{"idle"}) {
		t.Errorf("retire reasons = %v，期望 [idle]", reasons)
	}
}

func TestEphemeralDisconnectedSafetyNet(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.mu.Lock()
	fs.acquireFail = connect.NewError(connect.CodeUnavailable, errors.New("server 不可达"))
	fs.mu.Unlock()

	var poweredOff atomic.Int32
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 5 * time.Second,
		IdleTimeout:      150 * time.Millisecond,
		MaxLifetime:      10 * time.Second,
		PoweroffOnExit:   true,
		PoweroffFn: func() error {
			poweredOff.Add(1)
			return nil
		},
	})

	start := time.Now()
	if err := r.Run(t.Context()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("持续断连退出过慢：%s", elapsed)
	}
	if poweredOff.Load() != 1 {
		t.Errorf("PoweroffFn 调用 %d 次，期望 1 次", poweredOff.Load())
	}
}
