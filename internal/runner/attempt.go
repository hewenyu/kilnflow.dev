package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	// startAttemptTotalTimeout 是取 JobSpec 的总时长上限：期间对可重试的错误退避重试，超过后放弃。
	startAttemptTotalTimeout = 5 * time.Minute
	// startAttemptTimeout 是单次 StartAttempt 的超时。
	startAttemptTimeout = 30 * time.Second
	// attemptRunnerFallbackName 是读不到主机名时一次性 Runner 在 job 日志中的名称。
	attemptRunnerFallbackName = "attempt"
	// attemptDirName 是数据目录中放一次性 Runner 自己的文件的子目录：挂进 job 容器的 kiln-runner 副本和 git 凭据通道的 socket。
	attemptDirName     = "attempt"
	attemptSockDirName = "sock"
)

// RunAttempt 以一次性模式执行一次 attempt（托管执行）：用只对这次 attempt 有效的 token 向 server 取 JobSpec，执行并提交
// 结果后返回。不注册、不自升级、不清理缓存。返回 nil 表示结果已提交（不论 job 成败）或 attempt 已失效；拿不到 JobSpec
// 或结果提交不了时返回错误。
func RunAttempt(ctx context.Context, cfg *Config, server, token string, log *slog.Logger) error {
	exe, err := selfPath()
	if err != nil {
		return err
	}
	r := newAttemptRunner(cfg, runnerkit.NewAttemptClient(server, token), log, detectHost(ctx, cfg), exe)
	return r.runAttempt(ctx)
}

// newAttemptRunner 创建一次性 Runner：没有注册身份，只提供 oci executor。它接哪些 job 由托管池声明的能力决定（调度已经
// 按它过滤），不看数据目录里有没有 config.toml：BuildKit 总是开启。
func newAttemptRunner(cfg *Config, c *runnerkit.Client, log *slog.Logger, host hostInfo, exe string) *Runner {
	host.executors = slices.DeleteFunc(slices.Clone(host.executors), func(e string) bool { return e == string(workflow.ExecutorHost) })
	attemptCfg := *cfg
	attemptCfg.Buildkit = true
	r := newRunnerWith(&attemptCfg, &State{Name: attemptRunnerName()}, c, log, host, exe)
	r.requireExecutor = true
	return r
}

// attemptRunnerName 返回一次性 Runner 在 job 日志中的名称：主机名的第一段。
func attemptRunnerName() string {
	host, err := os.Hostname()
	if err != nil {
		return attemptRunnerFallbackName
	}
	name, _, _ := strings.Cut(host, ".")
	return cmp.Or(name, attemptRunnerFallbackName)
}

// runAttempt 取 JobSpec 并用常驻 Runner 的同一份代码执行（job.runAndComplete）。
func (r *Runner) runAttempt(ctx context.Context) error {
	unlock, err := r.cfg.home().Lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := makeDataDirs(r.cfg); err != nil {
		return err
	}
	if err := r.stageInDataDir(); err != nil {
		return fmt.Errorf("准备数据目录：%w", err)
	}
	spec, cancelled, err := r.startAttempt(ctx)
	if errors.Is(err, runnerkit.ErrStale) {
		r.log.Warn("attempt 已失效，不执行", "err", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("取 JobSpec 失败：%w", err)
	}
	if cancelled {
		r.log.Info("job 已请求取消，不执行")
		return nil
	}
	r.log.Info(Program.Name+" 一次性执行", "attempt", spec.Ref.AttemptId, "server", r.c.Server(), "platforms", r.host.platforms,
		"executors", r.host.executors, "version", buildinfo.Version())
	err = r.newJob(spec).runAndComplete(ctx)
	if err != nil && !errors.Is(err, runnerkit.ErrStale) {
		return fmt.Errorf("提交结果失败：%w", err)
	}
	return nil
}

// startAttempt 向 Server 取这次 attempt 的 JobSpec：可重试的错误在 startAttemptTotalTimeout 内退避重试，ErrStale 立即返回；
// job 已请求取消时返回 cancelled=true。
func (r *Runner) startAttempt(ctx context.Context) (*runnerv1.JobSpec, bool, error) {
	sctx, cancel := context.WithTimeout(ctx, startAttemptTotalTimeout)
	defer cancel()
	req := &runnerv1.StartAttemptRequest{Version: buildinfo.Version(), Platform: r.host.platforms[0]}
	resp, err := runnerkit.Retry(sctx, 0, func() (*runnerv1.StartAttemptResponse, error) {
		cctx, cancel := context.WithTimeout(sctx, startAttemptTimeout)
		defer cancel()
		resp, err := runnerkit.Call(cctx, r.c, r.c.RPC().StartAttempt, req)
		if err != nil {
			r.log.Warn("StartAttempt 失败", "err", err)
		}
		return resp, err
	})
	if err != nil {
		return nil, false, err
	}
	if resp.GetCancelled() {
		return nil, true, nil
	}
	if resp.GetJob().GetRef() == nil {
		return nil, false, errors.New("取 JobSpec 的回复中没有 job")
	}
	return resp.Job, false, nil
}

// stageInDataDir 把要挂进 job 容器的两样东西放到数据目录下：kiln-runner 的副本和 git 凭据通道的 socket 目录。托管平台上
// 一次性 Runner 自己可能跑在容器里，job 容器由宿主机的 docker 启动（两者是兄弟容器），docker 只看得见宿主机上的路径——
// 数据目录是，Runner 容器里的程序文件和临时目录不是。
func (r *Runner) stageInDataDir() error {
	dir := r.cfg.path(attemptDirName)
	sock := filepath.Join(dir, attemptSockDirName)
	if err := os.MkdirAll(sock, 0o700); err != nil {
		return err
	}
	exe := filepath.Join(dir, Program.Name)
	if err := copyExecutable(r.exe, exe); err != nil {
		return err
	}
	r.exe, r.gitSocketParent = exe, sock
	return nil
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
