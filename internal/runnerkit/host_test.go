package runnerkit

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRemoveTreeReadOnlyFile(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "tree")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(sub, "readonly.txt")
	if err := os.WriteFile(roFile, []byte("locked"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roFile, 0o444); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(sub, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveTree(dir); err != nil {
		t.Fatalf("RemoveTree 应删除只读文件与目录：%v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("目录应已删除：%v", err)
	}
}

func TestTotalMemoryAndFingerprint(t *testing.T) {
	t.Parallel()
	if mem := TotalMemory(t.Context()); mem <= 0 {
		t.Fatalf("TotalMemory = %d", mem)
	}
	fp := HostFingerprint(t.Context())
	switch runtime.GOOS {
	case "darwin":
		if fp["macos"] == "" {
			t.Errorf("HostFingerprint 缺少 macos：%v", fp)
		}
	case "windows":
		if fp["windows"] == "" {
			t.Errorf("HostFingerprint 缺少 windows：%v", fp)
		}
	}
}
