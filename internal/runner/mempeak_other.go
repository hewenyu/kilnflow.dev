//go:build !linux

package runner

func containerPeakMemoryBytes(string) int64 { return 0 }
