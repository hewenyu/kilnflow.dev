//go:build linux

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func preparePlatformCacheDisk(ctx context.Context, opts CacheDiskOptions) string {
	paths := linuxCachePaths{
		mountDir:   linuxCacheMountDir,
		kilnDir:    linuxCacheDir,
		dockerRoot: linuxDockerRootDir,
		daemonJSON: linuxDockerDaemonJSON,
	}
	return prepareLinuxCacheDisk(ctx, opts, realLinuxDiskOps{}, paths)
}

type realLinuxDiskOps struct{}

func lookLinuxCommand(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		cand := filepath.Join(dir, name)
		st, err := os.Stat(cand)
		if err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", exec.ErrNotFound
}

func runLinuxCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	bin, err := lookLinuxCommand(name)
	if err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
		return out, err
	}
	return out, nil
}

func (realLinuxDiskOps) IsBlockDevice(devPath string) bool {
	st, err := os.Stat(devPath)
	return err == nil && st.Mode()&os.ModeDevice != 0 && st.Mode()&os.ModeCharDevice == 0
}

func (realLinuxDiskOps) IsMounted(ctx context.Context, mountDir string) bool {
	_, err := runLinuxCommand(ctx, "mountpoint", "-q", mountDir)
	return err == nil
}

func (realLinuxDiskOps) ProbeFSType(ctx context.Context, devPath string) string {
	out, err := runLinuxCommand(ctx, "blkid", "-o", "value", "-s", "TYPE", devPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (realLinuxDiskOps) FormatExt4(ctx context.Context, devPath, label string) error {
	_, err := runLinuxCommand(ctx, "mkfs.ext4", "-F", "-L", label, devPath)
	return err
}

func (realLinuxDiskOps) FsckExt4(ctx context.Context, devPath string) (int, error) {
	bin, err := lookLinuxCommand("e2fsck")
	if err != nil {
		return -1, err
	}
	err = exec.CommandContext(ctx, bin, "-p", devPath).Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode(), err
	}
	return -1, err
}

func (realLinuxDiskOps) MountExt4(ctx context.Context, devPath, mountDir string) error {
	_, err := runLinuxCommand(ctx, "mount", "-o", "noatime", devPath, mountDir)
	return err
}

func (realLinuxDiskOps) Unmount(ctx context.Context, mountDir string) error {
	_, err := runLinuxCommand(ctx, "umount", mountDir)
	return err
}

func (realLinuxDiskOps) MkdirAll(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

func (realLinuxDiskOps) HasCommand(name string) bool {
	_, err := lookLinuxCommand(name)
	return err == nil
}

func (realLinuxDiskOps) SystemctlIsActive(ctx context.Context, unit string) bool {
	_, err := runLinuxCommand(ctx, "systemctl", "is-active", "--quiet", unit)
	return err == nil
}

func (realLinuxDiskOps) SystemctlStop(ctx context.Context, units ...string) error {
	args := append([]string{"stop"}, units...)
	_, err := runLinuxCommand(ctx, "systemctl", args...)
	return err
}

func (realLinuxDiskOps) SystemctlStart(ctx context.Context, unit string) error {
	_, err := runLinuxCommand(ctx, "systemctl", "start", unit)
	return err
}

func (realLinuxDiskOps) ReadFile(filePath string) ([]byte, error) {
	return os.ReadFile(filePath)
}

func (realLinuxDiskOps) WriteFileAtomic(filePath string, data []byte, perm os.FileMode) error {
	parent := filepath.Dir(filePath)
	tmp, err := os.CreateTemp(parent, ".daemon.json.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (realLinuxDiskOps) ClearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
