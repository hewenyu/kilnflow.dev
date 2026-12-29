//go:build !windows

package runnerkit

import (
	"context"
	"fmt"
	"runtime"
	"time"
)

func installWindowsService(_ context.Context, _ *Home, _ string, _ time.Duration) (string, error) {
	return "", fmt.Errorf("不支持的系统 %s", runtime.GOOS)
}

func uninstallWindowsService(_ context.Context, _ *Home, _ time.Duration) error {
	return nil
}
