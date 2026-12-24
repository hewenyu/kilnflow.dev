package runner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// testAttemptToken 是测试中一次性 Runner 的 attempt token。
const testAttemptToken = "kiln-attempt-test"

// newTestAttemptRunner 创建连接到 fs 的一次性 Runner（数据目录中没有 config.toml、没有注册信息），fs 只接受 attempt
// token。docker 为空时本机没有 oci executor；本机的 executor 总是带着 host（一次性模式应把它去掉）。
func newTestAttemptRunner(t *testing.T, fs *fakeServer, docker string) *Runner {
	t.Helper()
	cfg := &Config{Dir: t.TempDir(), Docker: dockerDisabled, DiskHighWatermark: 100, probeTimeout: testProbeTimeout}
	executors := []string{string(workflow.ExecutorHost)}
	if docker != "" {
		cfg.Docker = docker
		executors = append(executors, string(workflow.ExecutorOCI))
	}
	fs.mu.Lock()
	fs.token = testAttemptToken
	fs.mu.Unlock()
	host := hostInfo{platforms: []string{runnerkit.NativePlatform()}, executors: executors, totalCPU: 8, totalMem: 16 << 30}
	return newAttemptRunner(cfg, runnerkit.NewAttemptClient(fs.URL(), testAttemptToken), slog.New(slog.DiscardHandler), host, testExe(t))
}

// revokedGiveUpWithin 是 token 作废后一次性 Runner 放弃的期限：远小于取 JobSpec、提交结果的重试总时长，
// 当作可重试的错误处理时会超过它。
const revokedGiveUpWithin = 30 * time.Second

// runAttemptWithin 执行一次性 Runner，超过 d 没有返回时测试失败（不等重试的总时长）。
func runAttemptWithin(t *testing.T, r *Runner, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.runAttempt(t.Context()) }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s 内没有返回：token 作废后应立即放弃", d)
		return nil
	}
}

// ociAttempt 返回在 oci executor 上执行 steps 的 JobSpec。
func ociAttempt(attempt int64, steps ...*runnerv1.Step) *runnerv1.JobSpec {
	spec := hostJob(attempt, steps...)
	spec.Executor = &runnerv1.ExecutorSpec{Kind: string(workflow.ExecutorOCI), Image: "alpine@sha256:abc", Platform: runnerkit.NativePlatform()}
	return spec
}

// 一次性 Runner：用 attempt token 取 JobSpec（不认证），在没有 config.toml 的数据目录中建好子目录，执行并提交结果。
func TestRunAttempt(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	docker, _ := fakeDocker(t)
	r := newTestAttemptRunner(t, fs, docker)
	fs.attemptSpec = ociAttempt(1, bash("build", "true"))

	if err := r.runAttempt(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, log := completedJob(fs, 1)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	starts := fs.startRequests()
	if len(starts) != 1 || starts[0].Version != buildinfo.Version() || starts[0].Platform != runnerkit.NativePlatform() {
		t.Errorf("StartAttempt 请求 = %v", starts)
	}
	fs.mu.Lock()
	auths := fs.authCalls
	fs.mu.Unlock()
	if auths != 0 {
		t.Errorf("一次性 Runner 认证了 %d 次", auths)
	}
	for _, d := range []string{casDirName, rtDirName, gitDirName, workDirName, toolcacheDirName} {
		if !exists(r.cfg.path(d)) {
			t.Errorf("数据目录中没有 %s", d)
		}
	}
	// 挂进 job 容器的 kiln-runner 和 git 凭据通道的 socket 目录都在数据目录下：job 容器是兄弟容器，docker 只看得见宿主机上的路径
	info, err := os.Stat(r.exe)
	if err != nil || !strings.HasPrefix(r.exe, r.cfg.Dir+string(filepath.Separator)) || info.Mode().Perm()&0o111 == 0 {
		t.Errorf("kiln-runner 的副本 %s 不在数据目录下或不可执行：%v，err=%v", r.exe, info, err)
	}
	if !strings.HasPrefix(r.gitSocketParent, r.cfg.Dir+string(filepath.Separator)) || !exists(r.gitSocketParent) {
		t.Errorf("git 凭据通道的 socket 目录 %q 不在数据目录下", r.gitSocketParent)
	}
}

// 本机不提供 JobSpec 的 executor（给了 host，或者没有 docker 却给了 oci）：按基础设施错误提交结果，不执行 step。
func TestRunAttemptUnsupportedExecutor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		docker bool
		spec   *runnerv1.JobSpec
	}{
		{"host", true, hostJob(1, bash("build", "true"))},
		{"没有 docker 的 oci", false, ociAttempt(1, bash("build", "true"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			docker, calls := fakeDocker(t)
			if !c.docker {
				docker = ""
			}
			r := newTestAttemptRunner(t, fs, docker)
			fs.attemptSpec = c.spec
			if err := r.runAttempt(t.Context()); err != nil {
				t.Fatalf("结果已提交时应返回 nil：%v", err)
			}
			got, log := completedJob(fs, 1)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classPrepare)
			if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("不应调用 docker：%v", err)
			}
		})
	}
}

// attempt token 已作废（Server 明确答复 Unauthenticated）：取 JobSpec 时立即放弃、不重试；执行中作废时放弃结果。
// 两种情况都不提交结果，返回 nil。
func TestRunAttemptTokenRevoked(t *testing.T) {
	t.Parallel()
	t.Run("取 JobSpec 时", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestAttemptRunner(t, fs, "")
		fs.attemptSpec = ociAttempt(1, bash("build", "true"))
		fs.token = "kiln-attempt-other"
		if err := runAttemptWithin(t, r, revokedGiveUpWithin); err != nil {
			t.Fatalf("attempt 已失效时应返回 nil：%v", err)
		}
		if n := len(fs.startRequests()); n != 1 {
			t.Errorf("StartAttempt %d 次，token 作废后不应重试", n)
		}
		if c := fs.completeCalls(); len(c) != 0 {
			t.Errorf("不应提交结果：%v", c)
		}
	})
	t.Run("执行中", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		docker, _ := fakeDocker(t)
		r := newTestAttemptRunner(t, fs, docker)
		fs.attemptSpec = ociAttempt(1, bash("build", "true"))
		fs.secretsHook = func() {
			fs.mu.Lock()
			fs.token = "kiln-attempt-other"
			fs.mu.Unlock()
		}
		if err := runAttemptWithin(t, r, revokedGiveUpWithin); err != nil {
			t.Fatalf("attempt 已失效时应返回 nil：%v", err)
		}
		if c := fs.completeCalls(); len(c) != 0 {
			t.Errorf("不应提交结果：%v", c)
		}
	})
}

// StartAttempt 暂时失败（Unavailable）后退避重试，成功后照常执行。
func TestRunAttemptStartRetry(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	docker, _ := fakeDocker(t)
	r := newTestAttemptRunner(t, fs, docker)
	fs.attemptSpec = ociAttempt(1, bash("build", "true"))
	fs.startErrs = []error{connect.NewError(connect.CodeUnavailable, errors.New("Server 正在重启"))}
	if err := r.runAttempt(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(fs.startRequests()); n != 2 {
		t.Errorf("StartAttempt %d 次，期望 2 次", n)
	}
	got, log := completedJob(fs, 1)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
}

// 拿不到 JobSpec（Server 拒绝、回复中没有 job）或结果提交不了时返回错误（kiln-runner attempt 以非 0 退出）。
func TestRunAttemptFails(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(fs *fakeServer)
	}{
		{"Server 不支持", func(fs *fakeServer) {
			fs.startErrs = []error{connect.NewError(connect.CodeUnimplemented, errors.New("托管执行尚未接入"))}
		}},
		{"回复中没有 job", func(fs *fakeServer) { fs.attemptSpec = nil }},
		{"提交结果被拒绝", func(fs *fakeServer) {
			fs.completeErrs = []error{connect.NewError(connect.CodeInvalidArgument, errors.New("结果无效"))}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			docker, _ := fakeDocker(t)
			r := newTestAttemptRunner(t, fs, docker)
			fs.attemptSpec = ociAttempt(1, bash("build", "true"))
			c.setup(fs)
			if err := r.runAttempt(t.Context()); err == nil {
				t.Fatal("应返回错误")
			}
			if got := fs.completeCalls(); len(got) != 0 {
				t.Errorf("Server 不应收到结果：%v", got)
			}
		})
	}
}

// 收到退出信号（ctx 结束）：按"Runner 正在退出"提交基础设施错误，结果已提交，返回 nil。
func TestRunAttemptShutdown(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	docker, _ := fakeDocker(t)
	r := newTestAttemptRunner(t, fs, docker)
	fs.attemptSpec = ociAttempt(1, bash("build", "true"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs.secretsHook = cancel
	if err := r.runAttempt(ctx); err != nil {
		t.Fatal(err)
	}
	got, log := completedJob(fs, 1)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classRunnerShutdown)
}

// 一次性 Runner 接哪些 job 由托管池声明的能力决定：数据目录里没有 config.toml（buildkit 默认关闭）也执行需要 BuildKit 的 job。
func TestRunAttemptBuildkit(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	docker, calls := fakeDocker(t)
	r := newTestAttemptRunner(t, fs, docker)
	const buildkit = "moby/buildkit@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	spec := ociAttempt(1, bash("build", "true"))
	spec.Executor.BuildkitImage = buildkit
	fs.attemptSpec = spec

	if err := r.runAttempt(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, log := completedJob(fs, 1)
	if strings.Contains(got.GetMessage()+log, "没有开启") {
		t.Fatalf("一次性 Runner 拒绝了需要 BuildKit 的 job：%s\n%s", got.GetMessage(), log)
	}
	if b, err := os.ReadFile(calls); err != nil || !strings.Contains(string(b), buildkit) {
		t.Fatalf("没有用到 BuildKit 镜像：err=%v\n%s", err, b)
	}
}

// job 已请求取消时 StartAttempt 返回 cancelled=true：一次性 Runner 不重试、不启动容器、不提交结果，直接返回 nil。
func TestRunAttemptCancelledBeforeStart(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	docker, calls := fakeDocker(t)
	r := newTestAttemptRunner(t, fs, docker)
	fs.attemptSpec = ociAttempt(1, bash("build", "true"))
	fs.attemptCancelled = true

	if err := runAttemptWithin(t, r, revokedGiveUpWithin); err != nil {
		t.Fatalf("已取消时应返回 nil：%v", err)
	}
	if n := len(fs.startRequests()); n != 1 {
		t.Errorf("StartAttempt %d 次，取消后不应重试", n)
	}
	if c := fs.completeCalls(); len(c) != 0 {
		t.Errorf("不应提交结果：%v", c)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("不应调用 docker：%v", err)
	}
}
