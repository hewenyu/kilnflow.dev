package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxCgroupWalkDepth = 6

func rusageMaxRSSBytes(maxRSS int64, goos string) int64 {
	if maxRSS <= 0 {
		return 0
	}
	if goos == "darwin" {
		return maxRSS
	}
	return maxRSS * 1024
}

func validContainerID(id string) bool {
	if id == "" {
		return false
	}
	for i := range len(id) {
		c := id[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// readCgroupPeakMemory 尽力从 cgroup 根目录读取指定容器的内存峰值（字节）：
// 优先检查 cgroup v2 的 memory.peak，其次检查 cgroup v1 的 memory.max_usage_in_bytes。
func readCgroupPeakMemory(root, containerID string) int64 {
	containerID = strings.TrimSpace(containerID)
	if root == "" || !validContainerID(containerID) {
		return 0
	}
	scopeName := "docker-" + containerID + ".scope"
	candidates := []string{
		filepath.Join(root, "system.slice", scopeName, "memory.peak"),
		filepath.Join(root, "docker", containerID, "memory.peak"),
		filepath.Join(root, "memory", "system.slice", scopeName, "memory.max_usage_in_bytes"),
		filepath.Join(root, "memory", "docker", containerID, "memory.max_usage_in_bytes"),
	}
	for _, p := range candidates {
		if v := readPositiveInt64(p); v > 0 {
			return v
		}
	}
	return walkCgroupPeakMemory(filepath.Clean(root), containerID, scopeName, 1)
}

func walkCgroupPeakMemory(dir, containerID, scopeName string, depth int) int64 {
	if depth > maxCgroupWalkDepth {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sub := filepath.Join(dir, entry.Name())
		if entry.Name() == containerID || entry.Name() == scopeName {
			if v := readPositiveInt64(filepath.Join(sub, "memory.peak")); v > 0 {
				return v
			}
			if v := readPositiveInt64(filepath.Join(sub, "memory.max_usage_in_bytes")); v > 0 {
				return v
			}
		}
		if v := walkCgroupPeakMemory(sub, containerID, scopeName, depth+1); v > 0 {
			return v
		}
	}
	return 0
}

func readPositiveInt64(p string) int64 {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
