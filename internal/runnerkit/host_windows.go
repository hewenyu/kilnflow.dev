//go:build windows

package runnerkit

import (
	"context"
	"fmt"
	"strconv"

	"golang.org/x/sys/windows"
)

const winTotalMemCmd = "(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory"

func totalMemory(ctx context.Context) (int64, bool) {
	for _, shell := range []string{"powershell", "pwsh"} {
		out := CmdOut(ctx, shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", winTotalMemCmd)
		if out == "" {
			continue
		}
		if n, err := strconv.ParseInt(out, 10, 64); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func hostFingerprint(_ context.Context) map[string]string {
	v := windows.RtlGetVersion()
	return map[string]string{
		"windows": fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber),
	}
}
