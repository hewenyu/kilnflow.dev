//go:build windows

package runner

import "os"

func processPeakMemoryBytes(*os.ProcessState) int64 { return 0 }
