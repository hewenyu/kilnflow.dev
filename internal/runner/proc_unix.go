//go:build unix

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

const accessExecute = 0x1

func hostPathListSep() string { return ":" }

func hostBasePath(extra []string) string {
	dirs := append(append([]string(nil), extra...), "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	return strings.Join(dirs, ":")
}

func applyHostOSJobEnv(env map[string]string, _ *attemptDirs) {
	if runtime.GOOS == "darwin" {
		env["LANG"] = "en_US.UTF-8"
	}
	if u, err := user.Current(); err == nil {
		env["USER"], env["LOGNAME"] = u.Username, u.Username
	}
	env["SHELL"] = "/bin/bash"
}

func lookPathIn(name, pathEnv, base string) string {
	if strings.Contains(name, "/") {
		return name
	}
	dirs := filepath.SplitList(pathEnv)
	if pathEnv == "" {
		dirs = []string{""}
	}
	for _, dir := range dirs {
		switch {
		case filepath.IsAbs(dir):
		case base != "":
			dir = joinRaw(base, dir)
		case dir == "":
			dir = "."
		}
		p := joinRaw(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && syscall.Access(p, accessExecute) == nil {
			return p
		}
	}
	return name
}

func runStepCmd(ctx context.Context, argv []string, dir string, env []string, out io.Writer) (int, int64, error) {
	//nolint:noctx // 取消由 waitCmd 处理：先 SIGTERM 整个进程组，宽限期后再 SIGKILL
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = pipeWaitDelay
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return -1, 0, userErrorf("启动 %s 失败：%v", argv[0], err)
		}
		return -1, 0, err
	}
	pgid := cmd.Process.Pid
	signalGroup := func(sig syscall.Signal) func() {
		return func() { _ = syscall.Kill(-pgid, sig) }
	}
	werr := waitCmd(ctx, cmd, hostStopGrace, signalGroup(syscall.SIGTERM), signalGroup(syscall.SIGKILL))
	peak := processPeakMemoryBytes(cmd.ProcessState)
	if ctx.Err() != nil {
		return -1, peak, ctx.Err()
	}
	code, err := exitStatus(werr)
	if errors.Is(err, exec.ErrWaitDelay) {
		fmt.Fprintln(out, "（step 已退出，但仍有后台进程占用输出，已关闭输出管道）")
		return 0, peak, nil
	}
	return code, peak, err
}

func groupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	//nolint:gosec // G702：调用方给出的程序和参数（git 与它的参数、step 的 PATH 中的 git），不经过 shell
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); return nil }
	cmd.WaitDelay = gitStopGrace
	return cmd
}
