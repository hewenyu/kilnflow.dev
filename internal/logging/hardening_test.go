package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDailyFileSizeRotationAndPrune(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	old := filepath.Join(dir, "srv-2026-12-01.1.log")
	if err := os.WriteFile(old, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openDailyFile(dir, "srv", 7*24*time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	f.maxBytes = 10
	if _, err := f.Write([]byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("过期分卷日志应被清理：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "srv-2026-12-26.1.log")); err != nil {
		t.Fatalf("超过单文件上限后应切分到 .1.log：%v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 || !strings.Contains(strings.Join(names, ","), "srv-2026-12-26.log") {
		t.Fatalf("日志文件异常：%v", names)
	}
}
