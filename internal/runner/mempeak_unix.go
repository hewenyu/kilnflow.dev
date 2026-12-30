//go:build unix

package runner

import (
	"os"
	"runtime"
	"syscall"
)

func processPeakMemoryBytes(ps *os.ProcessState) int64 {
	if ps == nil {
		return 0
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0
	}
	return rusageMaxRSSBytes(ru.Maxrss, runtime.GOOS)
}
