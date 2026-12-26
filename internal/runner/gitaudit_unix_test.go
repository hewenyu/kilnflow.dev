//go:build unix

package runner

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGitExecPathBoundedWait(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := filepath.Join(dir, "git")
	mustWrite(t, git, `#!/bin/sh
sh -c 'printf "%s\n" "$$" > "$KILN_TEST_PID_FILE"; exec 3>"$KILN_TEST_HOLD_FIFO"; printf "ok\n" >&3; exec sleep 600' &
if [ "$KILN_TEST_HANG" = 1 ]; then exec sleep 600; fi
echo /x/git-core
`)
	if err := os.Chmod(git, 0o755); err != nil {
		t.Fatal(err)
	}
	killPIDFile := func(pidFile string) {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	openHoldFIFO := func(t *testing.T, fifoPath, pidFile string) (ready <-chan struct{}, exited <-chan struct{}) {
		t.Helper()
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo：%v", err)
		}
		readyCh := make(chan struct{})
		exitedCh := make(chan struct{})
		go func() {
			defer close(exitedCh)
			f, err := os.Open(fifoPath)
			if err != nil {
				return
			}
			defer f.Close()
			br := bufio.NewReader(f)
			if line, err := br.ReadString('\n'); err == nil && strings.TrimSpace(line) == "ok" {
				close(readyCh)
			}
			var buf [64]byte
			for {
				if _, err := br.Read(buf[:]); err != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			killPIDFile(pidFile)
			for range 20 {
				select {
				case <-exitedCh:
					return
				default:
				}
				if w, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					_ = w.Close()
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			select {
			case <-exitedCh:
			case <-time.After(5 * time.Second):
			}
		})
		return readyCh, exitedCh
	}

	t.Run("直接子进程正常退出", func(t *testing.T) {
		sub := t.TempDir()
		pidFile := filepath.Join(sub, "pid")
		fifoPath := filepath.Join(sub, "hold.fifo")
		ready, exited := openHoldFIFO(t, fifoPath, pidFile)
		env := append(os.Environ(), "KILN_TEST_PID_FILE="+pidFile, "KILN_TEST_HOLD_FIFO="+fifoPath)
		done := make(chan error, 1)
		go func() {
			_, err := gitExecPath(t.Context(), git, "", env)
			done <- err
		}()
		var err error
		select {
		case err = <-done:
		case <-time.After(gitStopGrace + 20*time.Second):
			t.Fatal("后代持有管道时 gitExecPath 没有在宽松期限内因 WaitDelay 返回")
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("后代持有管道时应返回 exec.ErrWaitDelay，实际：%v", err)
		}
		select {
		case <-ready:
		default:
			t.Error("后代进程未按预期启动并持有管道")
		}
		select {
		case <-exited:
			t.Error("返回时后代进程应仍存活（持有管道），却已退出")
		default:
		}
	})

	t.Run("取消", func(t *testing.T) {
		sub := t.TempDir()
		pidFile := filepath.Join(sub, "pid")
		fifoPath := filepath.Join(sub, "hold.fifo")
		ready, exited := openHoldFIFO(t, fifoPath, pidFile)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		env := append(os.Environ(), "KILN_TEST_PID_FILE="+pidFile, "KILN_TEST_HOLD_FIFO="+fifoPath, "KILN_TEST_HANG=1")
		done := make(chan error, 1)
		go func() {
			_, err := gitExecPath(ctx, git, "", env)
			done <- err
		}()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("探针尚未就绪就提前返回：%v", err)
		case <-time.After(30 * time.Second):
			cancel()
			t.Fatal("等待探针启动超时")
		}
		cancel()
		var err error
		select {
		case err = <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("取消后 gitExecPath 没有在期限内返回")
		}
		if err == nil {
			t.Error("取消后应报错")
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			t.Errorf("取消应终止整个进程组而不是拖到 WaitDelay：%v", err)
		}
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			t.Error("取消后后代进程仍未退出（应随进程组一并终止）")
		}
	})
}

func TestLookPathInMatchesShell(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base := filepath.Join(root, "base")
	gitIn := func(dir string, mode os.FileMode) string {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "git")
		id, err := filepath.Rel(root, dir)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, p, "#!/bin/sh\necho "+id+"\n")
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	gitIn(base, 0o755)
	gitIn(filepath.Join(base, "rel"), 0o755)
	a := gitIn(filepath.Join(root, "a"), 0o755)
	b := gitIn(filepath.Join(root, "b"), 0o755)
	noexec := gitIn(filepath.Join(root, "noexec"), 0o644)
	others := gitIn(filepath.Join(root, "others"), 0o611)
	dirgit := filepath.Join(root, "dirgit")
	if err := os.MkdirAll(filepath.Join(dirgit, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	mustWrite(t, file, "")
	gitIn(filepath.Join(root, "far", "x"), 0o755)
	gitIn(filepath.Join(root, "x"), 0o755)
	if err := os.MkdirAll(filepath.Join(root, "far", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "far", "inner"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	cases := []string{
		"", ":", "::", ":" + b, b + ":", noexec + ":", noexec + "::", noexec + "::" + b, a + ":" + b, b + ":" + a,
		"rel:" + b, "./rel:" + b, "rel", "missing:" + b, "missing", file + ":" + b, dirgit + ":" + b, dirgit,
		noexec + ":" + b, noexec, others + ":" + b, others, noexec + ":rel", ":" + noexec,
		"missing/../rel:" + b, root + "/missing/../a:" + b, "rel/../rel:" + b,
		link + "/../x:" + b, link + "/../x", link + "/../../x:" + b,
	}
	if os.Getuid() != 0 {
		locked := gitIn(filepath.Join(root, "locked"), 0o755)
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		cases = append(cases, locked+":"+b, locked)
	}
	for _, p := range cases {
		cmd := exec.Command("/bin/sh", "-c", "git")
		cmd.Dir, cmd.Env = base, []string{"PATH=" + p}
		out, _ := cmd.Output()
		shell := strings.TrimSpace(string(out))
		got := lookPathIn("git", p, base)
		runner := ""
		if filepath.IsAbs(got) {
			b, err := os.ReadFile(got)
			if err != nil {
				t.Fatalf("PATH=%q：读 lookPathIn 选中的 %s：%v", p, got, err)
			}
			runner = strings.TrimSpace(strings.TrimPrefix(strings.Split(string(b), "\n")[1], "echo "))
		}
		if shell != runner {
			t.Errorf("PATH=%q：/bin/sh 执行的是 %q，lookPathIn 选的是 %q（%s）", p, shell, runner, got)
		}
	}
}

func TestHostGitEmptyPath(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	log := newTestShipper(t, fs)
	defer log.Close()
	realDir, err := gitExecPath(t.Context(), "git", "", os.Environ())
	if err != nil {
		t.Skip(err)
	}
	sys, err := lookPathOrSkip(t, "git")
	if err != nil {
		t.Fatal(err)
	}
	d := newTestDirs(t)
	h := &hostExec{d: d}
	if err := h.useGit(t.Context(), gitPlan{scope: "https://github.com", sock: "/s", exe: testExe(t)}, log); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(d.root, "core-step")
	if err := buildGitExecMirrorWith(core, realDir, "/bin/false", os.Symlink); err != nil {
		t.Fatal(err)
	}
	step := filepath.Join(d.ws, "sub")
	mustWrite(t, filepath.Join(step, "git"), "#!/bin/sh\nif [ \"$1\" = --exec-path ]; then echo '"+core+"'; exit 0; fi\nexec '"+sys+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(step, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if a := h.gitAccess(t.Context(), map[string]string{"PATH": ""}, "sub", log); a.realExecPath != core {
		t.Errorf("PATH 为空字符串：选中的 exec 目录是 %q，期望 step 目录下 git 的", a.realExecPath)
	}
	if a := h.gitAccess(t.Context(), map[string]string{}, "sub", log); a.execPath != "" {
		t.Errorf("没有设置 PATH 时不应建镜像：%+v", a)
	}
}
