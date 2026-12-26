//go:build unix

package runner

import "syscall"

func diskUsage(dir string) (total, free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	return blockUsage(st.Blocks, st.Bavail, toInt64(st.Bsize))
}

func toInt64[T uint32 | int64](v T) int64 { return int64(v) }
