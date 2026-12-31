package runner

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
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
	r := newTestRunner(t, fs)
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
	r := newTestRunner(t, fs)
	r.SetEphemeral(EphemeralOptions{
		Enabled:          true,
		FirstIdleTimeout: 10 * time.Second,
		IdleTimeout:      10 * time.Second,
		MaxLifetime:      10 * time.Second,
	})

	secondAcquire := acquireSignal(fs, 2)
	fs.addJob(hostJob(1, bash("work", "sleep 0.3 && echo ok")))

	_, errc := startRun(t, r)
	req2 := recv(t, secondAcquire, "第二次 Acquire")
	if req2.GetState().GetRunningJobs() != 0 {
		t.Errorf("单机单任务模式下第二次 Acquire 应在任务完成后发出，RunningJobs = %d", req2.GetState().GetRunningJobs())
	}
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

// 弹性临时 Runner 启动崩溃清理：清 rt/.extract-* 与 .download-*（保留 .locks 与完整安装）、
// 清 git 镜像顶层与 refs/**/*.lock（保留对象与正常文件）、跨 RunnerID 清残留 docker 对象（失败不阻断），
// 且 O(1) 水位检查未超限时跳过全盘 GC，超限时立即跑 GC 腾空间。
func TestEphemeralCacheRecover(t *testing.T) {
	t.Parallel()
	t.Run("轻量恢复与未超水位跳过GC", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("mock docker 脚本需要 /bin/sh")
		}
		dir := t.TempDir()
		dockerBin, callsLog := filepath.Join(dir, "docker"), filepath.Join(dir, "calls.log")
		script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$*" in
"info --format "*) echo "27.0.0" ;;
"ps -aq --filter label=dev.kiln.runner --filter status=exited --filter status=created --filter status=dead")
  printf 'old-c1\nold-c2\n' ;;
"network ls -q --filter label=dev.kiln.runner")
  printf 'net-busy\nnet-idle\n' ;;
"network rm net-busy")
  echo "network has active endpoints" >&2; exit 1 ;;
"volume ls -q --filter label=dev.kiln.runner --filter dangling=true")
  printf 'vol-old-1\n' ;;
esac
exit 0
`
		if err := os.WriteFile(dockerBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		fs := newFakeServer(t)
		cacheDir := t.TempDir()
		r := newTestRunner(t, fs, func(c *Config) {
			c.CacheDir = cacheDir
			c.Docker = dockerBin
			c.DiskHighWatermark = 80
			c.DiskLowWatermark = 65
		})
		r.host.executors = []string{"host", "oci"}
		var checkedDir string
		r.diskUsage = func(d string) (int64, int64, bool) {
			checkedDir = d
			return 100 << 20, 50 << 20, true // 50% < 80%
		}

		extractTmp := r.cfg.cachePath(rtDirName, ".extract-crash")
		downloadTmp := r.cfg.cachePath(rtDirName, ".download-crash")
		rtLock := r.cfg.cachePath(rtDirName, toolchain.LocksDirName, "abcd")
		rtValid := r.cfg.cachePath(rtDirName, "abcd", ".kiln-runtime.json")
		aged(t, extractTmp+"/", time.Minute)
		aged(t, downloadTmp, time.Minute)
		mustWrite(t, rtLock, "")
		mustWrite(t, rtValid, `{}`)

		repoDir := r.cfg.cachePath(gitDirName, "7.git")
		for _, f := range []string{"HEAD.lock", "packed-refs.lock", "shallow.lock", "config.lock", "index.lock", "refs/heads/main.lock", "refs/tags/v1.lock"} {
			mustWrite(t, filepath.Join(repoDir, filepath.FromSlash(f)), "lock")
		}
		keepGit := []string{
			filepath.Join(repoDir, "HEAD"),
			filepath.Join(repoDir, "refs", "heads", "main"),
			filepath.Join(repoDir, "objects", "pack", "keep.lock"), // 不遍历 objects/
		}
		for _, f := range keepGit {
			mustWrite(t, f, "keep")
		}
		// 放一个已超期缓存项：因未超水位，启动恢复不应触发全盘 GC 删除它
		expiredCache := r.cfg.cachePath(gitDirName, "99.git")
		aged(t, expiredCache+"/", CacheRetention+time.Hour)

		r.ephemeralCacheRecover(t.Context())

		if checkedDir != cacheDir {
			t.Errorf("水位检查目录 = %q，期望 %q", checkedDir, cacheDir)
		}
		if exists(extractTmp) || exists(downloadTmp) {
			t.Error("rt 临时残留应被清理")
		}
		if !exists(rtLock) || !exists(rtValid) {
			t.Error("rt/.locks 与完整 runtime 不应被清理")
		}
		for _, f := range []string{"HEAD.lock", "packed-refs.lock", "shallow.lock", "config.lock", "index.lock", "refs/heads/main.lock", "refs/tags/v1.lock"} {
			if exists(filepath.Join(repoDir, filepath.FromSlash(f))) {
				t.Errorf("git 锁文件 %s 应被清理", f)
			}
		}
		for _, f := range keepGit {
			if !exists(f) {
				t.Errorf("不应删除 %s", f)
			}
		}
		if !exists(expiredCache) {
			t.Error("未超水位时启动恢复不应跑全盘 GC")
		}
		wantCalls(t, dockerCalls(t, callsLog), []string{
			"ps -aq --filter label=dev.kiln.runner --filter status=exited --filter status=created --filter status=dead",
			"rm -f -v old-c1 old-c2",
			"network ls -q --filter label=dev.kiln.runner",
			"network rm net-busy",
			"network rm net-idle",
			"volume ls -q --filter label=dev.kiln.runner --filter dangling=true",
			"volume rm -f vol-old-1",
		})
	})

	t.Run("超水位立即GC腾空间", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		cacheDir := t.TempDir()
		r := newTestRunner(t, fs, func(c *Config) {
			c.CacheDir = cacheDir
			c.DiskHighWatermark = 80
			c.DiskLowWatermark = 65
		})
		r.diskUsage = func(string) (int64, int64, bool) {
			return 100 << 10, 10 << 10, true // 90% > 80%
		}
		oldItem := r.cfg.cachePath(gitDirName, "1.git")
		writeSized(t, oldItem, 30<<10, time.Hour)

		r.ephemeralCacheRecover(t.Context())
		if exists(oldItem) {
			t.Error("超水位时启动恢复应立即执行 GC 淘汰缓存")
		}
		if r.lastGC.IsZero() || LoadGCReport(r.cfg) == nil || r.report == nil {
			t.Errorf("超水位 GC 后应更新 lastGC、gc.json 与 report：lastGC=%v report=%v", r.lastGC, r.report != nil)
		}
	})
}

// 弹性临时 Runner 延迟空闲 GC：
// 1. 首次 Acquire 有任务时先执行任务，不在首单前跑全盘 GC；等队列空闲（Acquire 返回 0 任务）且距上次 GC >= 1h 时才跑完整 GC 并上报清单。
// 2. 缓存盘已有 <1h 的 gc.json 时，即使进入空闲也不重复执行全盘 GC。
func TestEphemeralDelayedIdleGC(t *testing.T) {
	t.Parallel()

	t.Run("首单前不GC_空闲后补GC并上报", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		fs.acquireEmptyAfter = 25 * time.Millisecond
		cacheDir := t.TempDir()
		r := newTestRunner(t, fs, func(c *Config) {
			c.CacheDir = cacheDir
			c.DiskHighWatermark = 80
			c.DiskLowWatermark = 65
		})
		r.idlePoll = 10 * time.Millisecond
		r.diskUsage = func(string) (int64, int64, bool) { return 100 << 20, 80 << 20, true }
		r.SetEphemeral(EphemeralOptions{
			Enabled:          true,
			FirstIdleTimeout: 5 * time.Second,
			IdleTimeout:      250 * time.Millisecond,
			MaxLifetime:      10 * time.Second,
		})

		expired := r.cfg.cachePath(gitDirName, "55.git")
		aged(t, expired+"/", CacheRetention+time.Hour)
		fs.addJob(hostJob(1, bash("work", "echo fast-job")))

		var firstAcquireSawExpired atomic.Bool
		var acquireCount atomic.Int32
		fs.mu.Lock()
		fs.acquireHook = func(_ *runnerv1.AcquireRequest) {
			if acquireCount.Add(1) == 1 {
				firstAcquireSawExpired.Store(exists(expired))
			}
		}
		fs.mu.Unlock()

		if err := r.Run(t.Context()); err != nil {
			t.Fatalf("Run = %v", err)
		}
		if !firstAcquireSawExpired.Load() {
			t.Fatal("首单 Acquire 前不应执行全盘 GC")
		}
		if exists(expired) {
			t.Error("进入空闲窗口后应执行完整 GC 删除超期缓存")
		}
		if saved := LoadGCReport(r.cfg); saved == nil || saved.Removed < 1 {
			t.Errorf("空闲 GC 应写入 cacheDir/gc.json：%+v", saved)
		}
		hasReport := false
		for _, req := range fs.acquireRequests() {
			if req.GetState().GetCacheReport() != nil {
				hasReport = true
				break
			}
		}
		if !hasReport {
			t.Error("空闲 GC 后应刷新并在后续 Acquire 上报 CacheReport")
		}
	})

	t.Run("复用缓存盘近期gc.json时跳过空闲GC", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		fs.acquireEmptyAfter = 20 * time.Millisecond
		cacheDir := t.TempDir()
		r := newTestRunner(t, fs, func(c *Config) {
			c.CacheDir = cacheDir
			c.DiskHighWatermark = 80
			c.DiskLowWatermark = 65
		})
		r.diskUsage = func(string) (int64, int64, bool) { return 100 << 20, 80 << 20, true }
		r.SetEphemeral(EphemeralOptions{
			Enabled:          true,
			FirstIdleTimeout: 120 * time.Millisecond,
			IdleTimeout:      120 * time.Millisecond,
			MaxLifetime:      10 * time.Second,
		})

		recentAt := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		saveGCReport(r.cfg, &GCReport{At: recentAt, Removed: 2})
		expired := r.cfg.cachePath(gitDirName, "66.git")
		aged(t, expired+"/", CacheRetention+time.Hour)

		if err := r.Run(t.Context()); err != nil {
			t.Fatalf("Run = %v", err)
		}
		if !exists(expired) {
			t.Error("距离缓存盘 gc.json 记录不足 GCInterval 时不应执行空闲 GC")
		}
		if got := LoadGCReport(r.cfg); got == nil || !got.At.Equal(recentAt) {
			t.Errorf("不应覆盖近期 gc.json：%+v", got)
		}
	})
}
