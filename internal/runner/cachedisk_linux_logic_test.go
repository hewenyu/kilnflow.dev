package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeLinuxDiskOps struct {
	blockDevices     map[string]bool
	mounted          map[string]bool
	fsType           string
	fsckRC           int
	fsckErr          error
	formatErr        error
	mountFails       int
	mountErr         error
	mkdirErr         map[string]error
	commands         map[string]bool
	activeUnits      map[string]bool
	startFails       int
	calls            []string
	dockerStartCalls int
	daemonWrites     int
}

func (f *fakeLinuxDiskOps) IsBlockDevice(devPath string) bool { return f.blockDevices[devPath] }

func (f *fakeLinuxDiskOps) IsMounted(_ context.Context, mountDir string) bool {
	return f.mounted[mountDir]
}

func (f *fakeLinuxDiskOps) ProbeFSType(_ context.Context, _ string) string { return f.fsType }

func (f *fakeLinuxDiskOps) FormatExt4(_ context.Context, devPath, label string) error {
	f.calls = append(f.calls, "mkfs:"+devPath+":"+label)
	return f.formatErr
}

func (f *fakeLinuxDiskOps) FsckExt4(_ context.Context, devPath string) (int, error) {
	f.calls = append(f.calls, "fsck:"+devPath)
	return f.fsckRC, f.fsckErr
}

func (f *fakeLinuxDiskOps) MountExt4(_ context.Context, devPath, mountDir string) error {
	f.calls = append(f.calls, "mount:"+devPath+":"+mountDir)
	if f.mountFails > 0 {
		f.mountFails--
		return errors.New("mount failed")
	}
	if f.mountErr != nil {
		return f.mountErr
	}
	if f.mounted == nil {
		f.mounted = map[string]bool{}
	}
	f.mounted[mountDir] = true
	return nil
}

func (f *fakeLinuxDiskOps) Unmount(_ context.Context, mountDir string) error {
	f.calls = append(f.calls, "umount:"+mountDir)
	return nil
}

func (f *fakeLinuxDiskOps) MkdirAll(dir string) error {
	if f.mkdirErr != nil && f.mkdirErr[dir] != nil {
		return f.mkdirErr[dir]
	}
	return os.MkdirAll(dir, 0o755)
}

func (f *fakeLinuxDiskOps) HasCommand(name string) bool { return f.commands[name] }

func (f *fakeLinuxDiskOps) SystemctlIsActive(_ context.Context, unit string) bool {
	return f.activeUnits[unit]
}

func (f *fakeLinuxDiskOps) SystemctlStop(_ context.Context, units ...string) error {
	f.calls = append(f.calls, "systemctl:stop:"+strings.Join(units, ","))
	for _, u := range units {
		delete(f.activeUnits, u)
	}
	return nil
}

func (f *fakeLinuxDiskOps) SystemctlStart(_ context.Context, unit string) error {
	f.dockerStartCalls++
	f.calls = append(f.calls, "systemctl:start:"+unit)
	if f.startFails > 0 {
		f.startFails--
		return errors.New("docker start failed")
	}
	return nil
}

func (f *fakeLinuxDiskOps) ReadFile(filePath string) ([]byte, error) {
	return os.ReadFile(filePath)
}

func (f *fakeLinuxDiskOps) WriteFileAtomic(filePath string, data []byte, perm os.FileMode) error {
	f.daemonWrites++
	f.calls = append(f.calls, "write:"+filePath)
	return os.WriteFile(filePath, data, perm)
}

func (f *fakeLinuxDiskOps) ClearDirContents(dir string) error {
	f.calls = append(f.calls, "clear:"+dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func TestPrepareLinuxCacheDisk(t *testing.T) {
	t.Parallel()

	newPaths := func(t *testing.T) linuxCachePaths {
		t.Helper()
		tmp := t.TempDir()
		return linuxCachePaths{
			mountDir:   filepath.Join(tmp, "mnt"),
			kilnDir:    filepath.Join(tmp, "mnt", "kiln"),
			dockerRoot: filepath.Join(tmp, "mnt", "docker"),
			daemonJSON: filepath.Join(tmp, "etc-docker", "daemon.json"),
		}
	}

	t.Run("设备超时不存在返回空并告警", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		ops := &fakeLinuxDiskOps{}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 15 * time.Millisecond, PollInterval: 5 * time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != "" || !strings.Contains(stderr.String(), "not found") {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
	})

	t.Run("全新空盘格式化挂载并合并已有 daemon.json", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.daemonJSON, []byte(`{"log-driver":"json-file","mtu":1460}`), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
			activeUnits:  map[string]bool{"docker.service": true},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q want=%q stderr=%s", got, paths.kilnDir, stderr.String())
		}
		raw, err := os.ReadFile(paths.daemonJSON)
		if err != nil {
			t.Fatal(err)
		}
		var merged map[string]any
		if err := json.Unmarshal(raw, &merged); err != nil {
			t.Fatal(err)
		}
		if merged["data-root"] != paths.dockerRoot || merged["log-driver"] != "json-file" || merged["mtu"] != float64(1460) {
			t.Fatalf("daemon.json 合并异常：%v", merged)
		}
		wantCalls := []string{
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
			"systemctl:stop:docker.service,docker.socket",
			"write:" + paths.daemonJSON,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("预烤镜像快路径跳过 stop 与重写 daemon.json 直接启动", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		origJSON := fmt.Sprintf(`{"data-root":%q,"log-driver":"json-file"}`, paths.dockerRoot)
		if err := os.WriteFile(paths.daemonJSON, []byte(origJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q want=%q", got, paths.kilnDir)
		}
		if ops.daemonWrites != 0 {
			t.Fatalf("预烤快路径不应重写 daemon.json，实际写入 %d 次", ops.daemonWrites)
		}
		wantCalls := []string{
			"fsck:" + dev,
			"mount:" + dev + ":" + paths.mountDir,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
		finalBytes, err := os.ReadFile(paths.daemonJSON)
		if err != nil || string(finalBytes) != origJSON {
			t.Fatalf("预烤 daemon.json 被意外修改：%q", finalBytes)
		}
	})

	t.Run("e2fsck rc>=4 自动重格式化且挂载失败重格式化重试一次", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			fsckRC:       4,
			mountFails:   1,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		wantCalls := []string{
			"fsck:" + dev,
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("e2fsck 缺失时不误格盘直接尝试挂载", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			fsckRC:       -1,
			fsckErr:      exec.ErrNotFound,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		wantCalls := []string{"fsck:" + dev, "mount:" + dev + ":" + paths.mountDir}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})
}

func TestPrepareLinuxCacheDiskDockerSelfHealAndRollback(t *testing.T) {
	t.Parallel()

	newPaths := func(t *testing.T) linuxCachePaths {
		t.Helper()
		tmp := t.TempDir()
		return linuxCachePaths{
			mountDir:   filepath.Join(tmp, "mnt"),
			kilnDir:    filepath.Join(tmp, "mnt", "kiln"),
			dockerRoot: filepath.Join(tmp, "mnt", "docker"),
			daemonJSON: filepath.Join(tmp, "etc-docker", "daemon.json"),
		}
	}

	t.Run("Docker 启动失败自动清空 dockerRoot 并重试一次", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(paths.dockerRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		staleFile := filepath.Join(paths.dockerRoot, "dirty-layer")
		if err := os.WriteFile(staleFile, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.daemonJSON, fmt.Appendf(nil, `{"data-root":%q}`, paths.dockerRoot), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			mounted:      map[string]bool{paths.mountDir: true},
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
			startFails:   1,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
			t.Fatalf("重试前应清空 dockerRoot 内的脏数据")
		}
		wantCalls := []string{
			"systemctl:start:docker.service",
			"systemctl:stop:docker.service,docker.socket",
			"clear:" + paths.dockerRoot,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("创建 kiln 子目录失败卸载并回退系统盘", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			mounted:      map[string]bool{paths.mountDir: true},
			mkdirErr:     map[string]error{paths.kilnDir: errors.New("read-only fs")},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != "" || !slices.Equal(ops.calls, []string{"umount:" + paths.mountDir}) {
			t.Fatalf("got=%q calls=%v", got, ops.calls)
		}
	})
}
