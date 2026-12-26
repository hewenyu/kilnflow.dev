//go:build windows

package runner

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsDiskUsage(t *testing.T) {
	t.Parallel()
	total, free, ok := diskUsage(t.TempDir())
	if !ok || total <= 0 || free < 0 || free > total {
		t.Fatalf("diskUsage = (%d, %d, %v)", total, free, ok)
	}
}

func TestWindowsOpenNetrcMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f := filepath.Join(root, "plain")
	mustWrite(t, f, "x")
	for _, p := range []string{`NUL\.netrc`, filepath.Join(f, ".netrc"), filepath.Join(root, "missing", ".netrc")} {
		if _, err := openNetrcFile(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("openNetrcFile(%q) = %v，期望 fs.ErrNotExist", p, err)
		}
	}
}

func TestWindowsLookPathIn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	gitRoot := filepath.Join(root, "Git")
	mustWrite(t, filepath.Join(a, "tool.cmd"), "@echo a\r\n")
	mustWrite(t, filepath.Join(b, "tool.exe"), "exe")
	mustWrite(t, filepath.Join(gitRoot, "cmd", "git.exe"), "git")
	mustWrite(t, filepath.Join(gitRoot, "usr", "bin", "bash.exe"), "bash")

	pathEnv := a + ";" + b + ";" + filepath.Join(gitRoot, "cmd")
	if got := lookPathIn("tool", pathEnv, ""); !strings.EqualFold(got, filepath.Join(a, "tool.cmd")) {
		t.Errorf("lookPathIn(tool) = %q", got)
	}
	if got := lookPathIn("tool.exe", pathEnv, ""); !strings.EqualFold(got, filepath.Join(b, "tool.exe")) {
		t.Errorf("lookPathIn(tool.exe) = %q", got)
	}
	if got := lookPathIn("bash", pathEnv, ""); !strings.EqualFold(got, filepath.Join(gitRoot, "usr", "bin", "bash.exe")) {
		t.Errorf("lookPathIn(bash) = %q", got)
	}
	if got := lookPathIn(`.\rel\tool.exe`, pathEnv, ""); got != `.\rel\tool.exe` {
		t.Errorf("带反斜杠的路径不应查 PATH：%q", got)
	}
}

func TestWindowsHostExecShells(t *testing.T) {
	t.Parallel()
	d := newTestDirs(t)
	h := &hostExec{d: d}
	env := map[string]string{"PATH": h.basePath()}
	h.jobEnv(env)

	t.Run("default pwsh or powershell", func(t *testing.T) {
		var out bytes.Buffer
		code, err := h.run(t.Context(), stepSpec{index: 0, script: "Write-Output 'hello-ps'\n", env: env}, &out)
		if err != nil || code != 0 || !strings.Contains(out.String(), "hello-ps") {
			t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
		}
	})

	t.Run("powershell propagates LASTEXITCODE", func(t *testing.T) {
		var out bytes.Buffer
		code, err := h.run(t.Context(), stepSpec{index: 1, shell: "powershell", script: "cmd.exe /c exit 7\n", env: env}, &out)
		if err != nil || code != 7 {
			t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
		}
	})

	t.Run("cmd", func(t *testing.T) {
		var out bytes.Buffer
		code, err := h.run(t.Context(), stepSpec{index: 2, shell: "cmd", script: "echo hello-cmd\nexit /b 0\n", env: env}, &out)
		if err != nil || code != 0 || !strings.Contains(out.String(), "hello-cmd") {
			t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
		}
	})
}

func TestWindowsHostExecJobObjectCleanup(t *testing.T) {
	t.Parallel()
	d := newTestDirs(t)
	h := &hostExec{d: d}
	env := map[string]string{"PATH": h.basePath()}
	h.jobEnv(env)

	pidFile := filepath.Join(d.ws, "bg.pid")
	script := "$p = Start-Process -FilePath powershell.exe -ArgumentList '-NoLogo','-NoProfile','-Command','Start-Sleep -Seconds 60' -PassThru -WindowStyle Hidden\n" +
		"Set-Content -Path '" + strings.ReplaceAll(pidFile, "'", "''") + "' -Value $p.Id\n" +
		"Write-Output 'started'\n"
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	code, err := h.run(ctx, stepSpec{index: 5, shell: "powershell", script: script, env: env}, &out)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("读取后台进程 PID：%v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("无效 PID %q：%v", string(b), err)
	}
	ph, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(ph) }()
	status, err := windows.WaitForSingleObject(ph, 2000)
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Errorf("后台进程 %d 在 step 结束后未被 Job Object 清理（status=%v err=%v）", pid, status, err)
	}
}
