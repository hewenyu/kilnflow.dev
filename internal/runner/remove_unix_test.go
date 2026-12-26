//go:build unix

package runner

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const gcAsNobodyEnv = "KILN_TEST_GC_AS_NOBODY_DIR"

const nobodyUID = 65534

func TestGCAsNobodyHelper(t *testing.T) {
	dir := os.Getenv(gcAsNobodyEnv)
	if dir == "" {
		t.Skip("只由 TestGCNonRootCannotHideRootOwned 调用")
	}
	cfg := &Config{Dir: dir, Docker: os.Getenv("KILN_TEST_DOCKER"), DiskHighWatermark: 100}
	rep := GC(t.Context(), cfg, GCOptions{Docker: cfg.Docker}, slog.New(slog.DiscardHandler))
	if err := json.NewEncoder(os.Stdout).Encode(rep); err != nil {
		t.Fatal(err)
	}
}

func TestGCNonRootCannotHideRootOwned(t *testing.T) {
	if os.Getuid() != 0 || runtime.GOOS != "linux" {
		t.Skip("需要在 Linux 上以 root 运行")
	}
	base := t.TempDir()
	if err := os.Chmod(filepath.Dir(base), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "runner.test")
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "kiln")
	owned := filepath.Join(dir, toolcacheDirName, "host", "1", "linux-arm64", "owned")
	rootCache := filepath.Join(dir, toolcacheDirName, "oci-root", "1", "linux-arm64", "root-cache")
	rootWork := filepath.Join(dir, workDirName, "999999")
	mustWrite(t, filepath.Join(owned, "f"), "x")
	mustWrite(t, filepath.Join(rootCache, "root-dir", "file"), "x")
	mustWrite(t, filepath.Join(rootWork, "ws", "root-dir", "file"), "x")
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(p, "root-dir") {
			return os.Chmod(p, map[bool]os.FileMode{true: 0o755, false: 0o644}[d.IsDir()])
		}
		return os.Chown(p, nobodyUID, nobodyUID)
	})
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, p := range []string{owned, rootCache, rootWork} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestGCAsNobodyHelper$")
	cmd.Env = append(os.Environ(), gcAsNobodyEnv+"="+dir, "KILN_TEST_DOCKER=")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobodyUID, Gid: nobodyUID}}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("以普通用户执行 GC：%v\n%s", err, out)
	}
	var rep GCReport
	line, _, _ := strings.Cut(string(out), "\n")
	if err := json.Unmarshal([]byte(line), &rep); err != nil {
		t.Fatalf("解析结果 %q：%v", out, err)
	}
	if exists(owned) {
		t.Error("普通用户自己的过期缓存应删除")
	}
	if !exists(rootCache) || !exists(rootWork) {
		t.Fatal("没有清理容器时，普通用户不可能删除 root 所有的目录")
	}
	if rep.Err() == nil || len(rep.Failures) != 2 {
		t.Fatalf("root 所有的对象删除失败应记为失败：%+v", rep)
	}
	for _, f := range rep.Failures {
		if !strings.Contains(f.Error, "permission denied") {
			t.Errorf("失败原因 = %q", f.Error)
		}
	}
	saved := LoadGCReport(&Config{Dir: dir})
	if saved == nil || len(saved.Failures) != 2 {
		t.Errorf("gc.json = %+v", saved)
	}
}
