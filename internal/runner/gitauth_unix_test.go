//go:build unix

package runner

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNetrcFIFO(t *testing.T) {
	t.Parallel()
	const u = "https://github.com/o/r.git"
	env, home := gitTestEnv(t)
	f := filepath.Join(home, ".netrc")
	if err := syscall.Mkfifo(f, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got := joinConflicts(gitAuthConflicts(u, t.TempDir(), env))
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("FIFO 的 netrc 等了 %v", d)
	}
	if !strings.Contains(got, "查询失败："+f+" 不是普通文件") {
		t.Errorf("FIFO：%q", got)
	}
}
