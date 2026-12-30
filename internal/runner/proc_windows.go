//go:build windows

package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	defaultWinPathExt     = ".COM;.EXE;.BAT;.CMD;.VBS;.JS;.WS;.MSC"
	defaultWinLookPathExt = ".COM;.EXE;.BAT;.CMD"
)

var windowsPassThroughEnv = []string{
	"SystemRoot",
	"WINDIR",
	"SystemDrive",
	"COMSPEC",
	"ProgramFiles",
	"ProgramFiles(x86)",
	"ProgramW6432",
	"CommonProgramFiles",
	"CommonProgramFiles(x86)",
	"CommonProgramW6432",
	"ProgramData",
	"NUMBER_OF_PROCESSORS",
	"PROCESSOR_ARCHITECTURE",
	"PROCESSOR_ARCHITEW6432",
	"OS",
	"USERNAME",
}

func hostPathListSep() string { return ";" }

func hostBasePath(extra []string) string {
	sysRoot := cmp.Or(os.Getenv("SystemRoot"), os.Getenv("WINDIR"), `C:\Windows`)
	candidates := make([]string, 0, len(extra)+7)
	candidates = append(candidates, extra...)
	candidates = append(candidates,
		filepath.Join(sysRoot, "System32"),
		sysRoot,
		filepath.Join(sysRoot, "System32", "Wbem"),
		filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0"),
		filepath.Join(sysRoot, "System32", "OpenSSH"),
	)
	for _, tool := range []string{"pwsh", "git"} {
		if p, err := exec.LookPath(tool); err == nil {
			candidates = append(candidates, filepath.Dir(p))
		}
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, d := range candidates {
		if d == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(d))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, d)
	}
	return strings.Join(out, ";")
}

func applyHostOSJobEnv(env map[string]string, d *attemptDirs) {
	if d != nil {
		roaming := filepath.Join(d.home, "AppData", "Roaming")
		local := filepath.Join(d.home, "AppData", "Local")
		_ = os.MkdirAll(roaming, 0o755)
		_ = os.MkdirAll(local, 0o755)
		env["USERPROFILE"] = d.home
		env["APPDATA"] = roaming
		env["LOCALAPPDATA"] = local
		env["TEMP"] = d.tmp
		env["TMP"] = d.tmp
	}
	for _, k := range windowsPassThroughEnv {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	env["PATHEXT"] = cmp.Or(os.Getenv("PATHEXT"), defaultWinPathExt)
}

func windowsPathExts(raw string) []string {
	if raw == "" {
		raw = defaultWinLookPathExt
	}
	var out []string
	for ext := range strings.SplitSeq(raw, ";") {
		if ext == "" {
			continue
		}
		if ext[0] != '.' {
			ext = "." + ext
		}
		out = append(out, ext)
	}
	return out
}

func isRegularFile(p string) bool {
	//nolint:gosec // G703：只查看 step 的 PATH 中的文件是否存在，不读写内容
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func lookPathIn(name, pathEnv, base string) string {
	if strings.ContainsAny(name, `/\`) || filepath.VolumeName(name) != "" {
		return name
	}
	exts := windowsPathExts(os.Getenv("PATHEXT"))
	hasExt := filepath.Ext(name) != ""
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) && base != "" {
			dir = joinRaw(base, dir)
		}
		p := joinRaw(dir, name)
		if hasExt && isRegularFile(p) {
			return p
		}
		for _, ext := range exts {
			if cand := p + ext; isRegularFile(cand) {
				return cand
			}
		}
	}
	if strings.EqualFold(name, "bash") || strings.EqualFold(name, "sh") {
		if gitPath := lookPathIn("git", pathEnv, base); gitPath != "git" {
			gitDir := filepath.Dir(gitPath)
			parent := filepath.Dir(gitDir)
			grandParent := filepath.Dir(parent)
			for _, root := range []string{parent, grandParent} {
				for _, rel := range []string{
					filepath.Join("bin", name+".exe"),
					filepath.Join("usr", "bin", name+".exe"),
				} {
					if cand := filepath.Join(root, rel); isRegularFile(cand) {
						return cand
					}
				}
			}
		}
	}
	return name
}

func runStepCmd(ctx context.Context, argv []string, dir string, env []string, out io.Writer) (int, int64, error) {
	//nolint:noctx // 取消由 waitCmd 处理：先 taskkill 进程树，宽限期后再结束 Job Object
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = pipeWaitDelay

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		job = 0
	}
	if job != 0 {
		defer func() { _ = windows.CloseHandle(job) }()
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return -1, 0, userErrorf("启动 %s 失败：%v", argv[0], err)
		}
		return -1, 0, err
	}
	pid := cmd.Process.Pid
	if job != 0 && pid > 0 && pid <= math.MaxUint32 {
		if ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
			_ = windows.AssignProcessToJobObject(job, ph)
			_ = windows.CloseHandle(ph)
		}
	}
	kill := func() {
		if job != 0 {
			_ = windows.TerminateJobObject(job, 1)
		}
		_ = cmd.Process.Kill()
	}
	stop := func() {
		cctx, cancel := context.WithTimeout(context.Background(), hostStopGrace)
		defer cancel()
		if exec.CommandContext(cctx, "taskkill", "/PID", strconv.Itoa(pid), "/T").Run() != nil {
			kill()
		}
	}
	werr := waitCmd(ctx, cmd, hostStopGrace, stop, kill)
	peak := processPeakMemoryBytes(cmd.ProcessState)
	kill()
	if ctx.Err() != nil {
		return -1, peak, ctx.Err()
	}
	code, err := exitStatus(werr)
	if errors.Is(err, exec.ErrWaitDelay) {
		fmt.Fprintln(out, "（step 已退出，但仍有后台进程占用输出，已结束这些进程）")
		return 0, peak, nil
	}
	return code, peak, err
}

func groupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	//nolint:gosec // G702：调用方给出的程序和参数（git 与它的参数、step 的 PATH 中的 git），不经过 shell
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			cctx, cancel := context.WithTimeout(context.Background(), gitStopGrace)
			defer cancel()
			//nolint:gosec // G702：固定调用 taskkill 终止子进程树，PID 为整数转换
			_ = exec.CommandContext(cctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
			_ = cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = gitStopGrace
	return cmd
}

func runForwarding(argv0 string, args, env []string, stderr io.Writer) int {
	//nolint:noctx,gosec // 远程助手由 git 控制生命周期，本进程只转发中断、等它退出；G702：真实的远程助手，参数原样来自 git，不经过 shell
	cmd := exec.Command(argv0, args...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "kiln-runner：无法运行 %s：%v\n", argv0, err)
		return 1
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	if err != nil {
		fmt.Fprintf(stderr, "kiln-runner：%s：%v\n", argv0, err)
		return 1
	}
	return 0
}
