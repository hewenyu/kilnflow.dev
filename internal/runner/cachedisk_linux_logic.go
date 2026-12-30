package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

type linuxDiskOps interface {
	IsBlockDevice(devPath string) bool
	IsMounted(ctx context.Context, mountDir string) bool
	ProbeFSType(ctx context.Context, devPath string) string
	FormatExt4(ctx context.Context, devPath, label string) error
	FsckExt4(ctx context.Context, devPath string) (exitCode int, err error)
	MountExt4(ctx context.Context, devPath, mountDir string) error
	Unmount(ctx context.Context, mountDir string) error
	MkdirAll(dir string) error
	HasCommand(name string) bool
	SystemctlIsActive(ctx context.Context, unit string) bool
	SystemctlStop(ctx context.Context, units ...string) error
	SystemctlStart(ctx context.Context, unit string) error
	ReadFile(filePath string) ([]byte, error)
	WriteFileAtomic(filePath string, data []byte, perm os.FileMode) error
	ClearDirContents(dir string) error
}

type linuxCachePaths struct {
	mountDir   string
	kilnDir    string
	dockerRoot string
	daemonJSON string
}

func prepareLinuxCacheDisk(ctx context.Context, opts CacheDiskOptions, ops linuxDiskOps, paths linuxCachePaths) string {
	opts = opts.normalized()
	devPath := "/dev/disk/by-id/google-" + opts.DeviceName
	if !waitLinuxBlockDevice(ctx, opts, ops, devPath) {
		return ""
	}
	if !ensureLinuxCacheMounted(ctx, opts, ops, devPath, paths.mountDir) {
		return ""
	}
	if err := ops.MkdirAll(paths.kilnDir); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to create %s, falling back to boot disk: %v\n", paths.kilnDir, err)
		_ = ops.Unmount(ctx, paths.mountDir)
		return ""
	}
	configureLinuxDockerCacheRoot(ctx, opts, ops, paths.daemonJSON, paths.dockerRoot)
	return paths.kilnDir
}

func waitLinuxBlockDevice(ctx context.Context, opts CacheDiskOptions, ops linuxDiskOps, devPath string) bool {
	deadline := time.Now().Add(opts.WaitTimeout)
	for {
		if ops.IsBlockDevice(devPath) {
			return true
		}
		if ctx.Err() != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk wait cancelled, falling back to boot disk\n")
			return false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk %s not found after %ds, falling back to boot disk\n", devPath, int(opts.WaitTimeout/time.Second))
			return false
		}
		runnerkit.SleepCtx(ctx, min(opts.PollInterval, rem))
		if ctx.Err() != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk wait cancelled, falling back to boot disk\n")
			return false
		}
	}
}

func ensureLinuxCacheMounted(ctx context.Context, opts CacheDiskOptions, ops linuxDiskOps, devPath, mountDir string) bool {
	if ops.IsMounted(ctx, mountDir) {
		return true
	}
	fsType := strings.TrimSpace(ops.ProbeFSType(ctx, devPath))
	if fsType == "" {
		if err := ops.FormatExt4(ctx, devPath, linuxCacheDiskLabel); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: mkfs.ext4 failed on %s, falling back to boot disk: %v\n", devPath, err)
			return false
		}
	} else {
		rc, fsckErr := ops.FsckExt4(ctx, devPath)
		if errors.Is(fsckErr, exec.ErrNotFound) {
			fmt.Fprintf(opts.Stderr, "kiln: warning: e2fsck not found, attempting mount directly on %s\n", devPath)
		} else if rc >= 4 {
			fmt.Fprintf(opts.Stderr, "kiln: warning: e2fsck exited %d on %s, reformatting\n", rc, devPath)
			if err := ops.FormatExt4(ctx, devPath, linuxCacheDiskLabel); err != nil {
				fmt.Fprintf(opts.Stderr, "kiln: warning: reformat mkfs.ext4 failed on %s, falling back to boot disk: %v\n", devPath, err)
				return false
			}
		}
	}
	if err := ops.MkdirAll(mountDir); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: mkdir %s failed, falling back to boot disk: %v\n", mountDir, err)
		return false
	}
	if err := ops.MountExt4(ctx, devPath, mountDir); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: mount failed on %s, reformatting and retrying once: %v\n", devPath, err)
		if fmtErr := ops.FormatExt4(ctx, devPath, linuxCacheDiskLabel); fmtErr != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk reformat retry failed on %s, falling back to boot disk: %v\n", devPath, fmtErr)
			return false
		}
		if retryErr := ops.MountExt4(ctx, devPath, mountDir); retryErr != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk mount retry failed on %s, falling back to boot disk: %v\n", devPath, retryErr)
			return false
		}
	}
	return true
}

func configureLinuxDockerCacheRoot(ctx context.Context, opts CacheDiskOptions, ops linuxDiskOps, daemonJSON, dockerRoot string) {
	if !ops.HasCommand("dockerd") {
		return
	}
	if err := ops.MkdirAll(dockerRoot); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to prepare %s: %v\n", dockerRoot, err)
		return
	}
	if err := ops.MkdirAll(filepath.Dir(daemonJSON)); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to prepare %s: %v\n", filepath.Dir(daemonJSON), err)
		return
	}
	hasSystemctl := ops.HasCommand("systemctl")
	dockerActive := hasSystemctl && (ops.SystemctlIsActive(ctx, "docker.service") || ops.SystemctlIsActive(ctx, "docker.socket"))
	if dockerActive || !isDockerDaemonJSONReady(ops, daemonJSON, dockerRoot) {
		if dockerActive {
			_ = ops.SystemctlStop(ctx, "docker.service", "docker.socket")
		}
		if err := mergeDockerDaemonJSON(ops, daemonJSON, dockerRoot); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to update %s: %v\n", daemonJSON, err)
			return
		}
	}
	if !hasSystemctl {
		return
	}
	if err := ops.SystemctlStart(ctx, "docker.service"); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: docker start failed, wiping %s and retrying once: %v\n", dockerRoot, err)
		_ = ops.SystemctlStop(ctx, "docker.service", "docker.socket")
		_ = ops.ClearDirContents(dockerRoot)
		if retryErr := ops.SystemctlStart(ctx, "docker.service"); retryErr != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: docker retry start failed: %v\n", retryErr)
		}
	}
}

func isDockerDaemonJSONReady(ops linuxDiskOps, daemonJSON, dockerRoot string) bool {
	raw, err := ops.ReadFile(daemonJSON)
	if err != nil || len(raw) == 0 {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return false
	}
	got, ok := data["data-root"].(string)
	return ok && got == dockerRoot
}

func mergeDockerDaemonJSON(ops linuxDiskOps, daemonJSON, dockerRoot string) error {
	data := make(map[string]any)
	if raw, err := ops.ReadFile(daemonJSON); err == nil && len(raw) > 0 {
		var loaded map[string]any
		if json.Unmarshal(raw, &loaded) == nil && loaded != nil {
			data = loaded
		}
	}
	data["data-root"] = dockerRoot
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return ops.WriteFileAtomic(daemonJSON, encoded, 0o644)
}
