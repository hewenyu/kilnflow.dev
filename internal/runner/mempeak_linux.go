//go:build linux

package runner

func containerPeakMemoryBytes(containerID string) int64 {
	return readCgroupPeakMemory(cgroupRoot, containerID)
}
