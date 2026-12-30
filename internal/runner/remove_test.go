package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

// 只删除数据目录中 Runner 管理的子目录里的对象；路径上有符号链接时拒绝，目标是符号链接时只删除链接。
func TestRemoverBoundaries(t *testing.T) {
	t.Parallel()
	cfg := &Config{Dir: t.TempDir()}
	rm := newRemover(cfg, "", 0)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "keep"), "x")

	for _, p := range []string{
		cfg.Dir,
		filepath.Join(cfg.Dir, "keys"),
		filepath.Join(cfg.Dir, "keys", "runner.ed25519"),
		filepath.Join(cfg.Dir, "runner.json"),
		filepath.Join(cfg.Dir, toolcacheDirName),
		filepath.Join(cfg.Dir, toolcacheDirName, "..", "..", filepath.Base(outside)),
		outside,
	} {
		if _, err := rm.remove(t.Context(), p); err == nil {
			t.Errorf("remove(%s) 应拒绝", p)
		}
	}

	// toolcache/host -> outside：不能通过符号链接删除数据目录之外的文件
	if runtime.GOOS != "windows" {
		if err := os.MkdirAll(cfg.path(toolcacheDirName), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, cfg.path(toolcacheDirName, "host")); err != nil {
			t.Fatal(err)
		}
		if _, err := rm.remove(t.Context(), cfg.path(toolcacheDirName, "host", "keep")); err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Errorf("路径上有符号链接时 remove = %v", err)
		}
		// 目标本身是符号链接：只删除链接
		if _, err := rm.remove(t.Context(), cfg.path(toolcacheDirName, "host")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(cfg.path(toolcacheDirName, "host")); !os.IsNotExist(err) {
			t.Errorf("符号链接没有删除：%v", err)
		}
		if !exists(filepath.Join(outside, "keep")) {
			t.Error("符号链接指向的文件被删除")
		}
	}

	// 普通目录（含只读子目录）和不存在的路径
	ws := cfg.path(workDirName, "9")
	mustWrite(t, filepath.Join(ws, "ro", "f"), "12345")
	if err := os.Chmod(filepath.Join(ws, "ro"), 0o555); err != nil {
		t.Fatal(err)
	}
	n, err := rm.remove(t.Context(), ws)
	if err != nil || n != 5 || exists(ws) {
		t.Errorf("remove(work/9) = %d, %v；存在 = %v", n, err, exists(ws))
	}
	if n, err := rm.remove(t.Context(), ws); err != nil || n != 0 {
		t.Errorf("删除不存在的路径 = %d, %v", n, err)
	}
}

// fakeCleanupDocker 生成一个模拟清理容器的 docker：记录参数，并像容器中的 rm 一样删除挂载目录中的内容。
func fakeCleanupDocker(t *testing.T) (bin, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fakeCleanupDocker 需要 /bin/sh")
	}
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "docker"), filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + log + `'
src=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-v" ]; then src="${2%%:*}"; fi
  shift
done
[ -n "$src" ] && rm -rf "$src"/* "$src"/.[!.]* 2>/dev/null
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// 当前用户删不掉时（容器中 root 写入的文件），用清理容器以 root 身份删除目录中的内容，再删除目录本身；
// 没有 docker 时返回权限错误。
func TestRemoverFallsBackToCleanupContainer(t *testing.T) {
	t.Parallel()
	docker, calls := fakeCleanupDocker(t)
	cfg := &Config{Dir: t.TempDir()}
	tc := cfg.path(toolcacheDirName, "oci-root", "1", "linux-arm64", "gocache")
	mustWrite(t, filepath.Join(tc, "f2", "x-d"), "data")
	mustWrite(t, filepath.Join(tc, ".hidden"), "h")

	// 第一次删除模拟"没有权限"（root 所有的目录），清理容器删掉内容后再删除目录本身
	denyOnce := func(rm *remover) {
		first := true
		rm.rmTree = func(p string) error {
			if first {
				first = false
				return &fs.PathError{Op: "unlinkat", Path: filepath.Join(p, "f2", "x-d"), Err: fs.ErrPermission}
			}
			return runnerkit.RemoveTree(p)
		}
	}

	noDocker := newRemover(cfg, "", 0)
	denyOnce(noDocker)
	if _, err := noDocker.remove(t.Context(), tc); err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("没有 docker 时 remove = %v，应为权限错误", err)
	}

	rm := newRemover(cfg, docker, 7)
	denyOnce(rm)
	n, err := rm.remove(t.Context(), tc)
	if err != nil || exists(tc) {
		t.Fatalf("remove = %d, %v；存在 = %v", n, err, exists(tc))
	}
	if n != 5 || !rm.used {
		t.Errorf("删除的字节数 = %d，used = %v", n, rm.used)
	}
	got := dockerCalls(t, calls)
	want := "run --rm --network none --user 0:0 --label dev.kiln.runner=7 -v " + tc + ":/x --entrypoint sh " + DefaultCleanupImage +
		" -c rm -rf /x/* /x/.[!.]* /x/..?*"
	if len(got) != 1 || got[0] != want {
		t.Errorf("docker 调用 = %q\n期望 %q", got, want)
	}
}

// 缓存目录独立时：remover 允许删缓存目录的缓存子目录与数据目录的 work/logs，但拒绝删系统盘的预装 rt/。
func TestRemoverSplitCacheDir(t *testing.T) {
	t.Parallel()
	cfg := &Config{Dir: t.TempDir(), CacheDir: t.TempDir()}
	rm := newRemover(cfg, "", 0)

	cacheItem := cfg.cachePath(rtDirName, "cached-rt")
	preinstalled := cfg.path(rtDirName, "golden-rt")
	workItem := cfg.path(workDirName, "12")
	cacheWork := cfg.cachePath(workDirName, "12")
	for _, p := range []string{cacheItem, preinstalled, workItem, cacheWork} {
		mustWrite(t, filepath.Join(p, "f"), "abc")
	}

	if _, err := rm.remove(t.Context(), preinstalled); err == nil || !exists(preinstalled) {
		t.Fatalf("应拒绝删除系统盘预装 runtime：%v", err)
	}
	if _, err := rm.remove(t.Context(), cacheWork); err == nil || !exists(cacheWork) {
		t.Fatalf("应拒绝删除缓存盘上的非白名单 work 目录：%v", err)
	}
	if n, err := rm.remove(t.Context(), cacheItem); err != nil || n != 3 || exists(cacheItem) {
		t.Fatalf("应允许删除缓存盘上的 rt：%d, %v", n, err)
	}
	if n, err := rm.remove(t.Context(), workItem); err != nil || n != 3 || exists(workItem) {
		t.Fatalf("应允许删除数据目录上的 work：%d, %v", n, err)
	}
}
