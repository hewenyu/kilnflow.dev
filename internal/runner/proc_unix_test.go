//go:build unix

package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHostExecCancelTerminatesChild(t *testing.T) {
	t.Parallel()
	h := &hostExec{d: newTestDirs(t)}
	env := map[string]string{"PATH": os.Getenv("PATH")}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "sleep.pid")
	tmpFile := pidFile + ".tmp"
	script := fmt.Sprintf("sleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nmv %q %q\nwait\n", tmpFile, tmpFile, pidFile)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := h.run(ctx, stepSpec{script: script, env: env}, &out)
		done <- err
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			n, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr == nil && n > 0 {
				pid = n
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("取消前 step 提前退出：%v（输出：%s）", err, out.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if pid == 0 {
		cancel()
		t.Fatalf("等待子进程写入 PID 超时（err=%v，输出：%s）", <-done, out.String())
	}

	cancelAt := time.Now()
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 context.Canceled，实际 %v", err)
	}
	if el := time.Since(cancelAt); el > 3*time.Second {
		t.Fatalf("取消后未及时退出（疑似子进程未关闭输出管道）：%s", el)
	}
	if !waitUnixProcessDead(pid, 2*time.Second) {
		t.Fatalf("取消后子进程 %d 仍在运行", pid)
	}
}

func waitUnixProcessDead(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		if runtime.GOOS == "linux" && linuxProcessZombieOrGone(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func linuxProcessZombieOrGone(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	return strings.Contains(string(b), "\nState:\tZ")
}
