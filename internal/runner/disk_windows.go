//go:build windows

package runner

import (
	"math"

	"golang.org/x/sys/windows"
)

func diskUsage(dir string) (total, free int64, ok bool) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, false
	}
	var avail, totalBytes uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &avail, &totalBytes, nil); err != nil {
		return 0, 0, false
	}
	if totalBytes > math.MaxInt64 || avail > math.MaxInt64 {
		return 0, 0, false
	}
	return int64(totalBytes), int64(avail), true
}
