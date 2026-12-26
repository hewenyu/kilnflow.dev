package toolchain

import (
	"slices"
	"time"
)

// ExpiresAt 返回安装目录下名为 name、最后使用时间为 lastUsed 的条目按保留策略到期的时间：装好的 runtime 是工具，
// 保留 Retention；安装残留（IsTemp）是过程数据，保留 tempRetention（由调用方给出过程数据的保留期）。
func ExpiresAt(name string, lastUsed time.Time, tempRetention time.Duration) time.Time {
	if IsTemp(name) {
		return lastUsed.Add(tempRetention)
	}
	return lastUsed.Add(Retention)
}

// EvictLRU 按容量回收装好的 runtime：总量超过 maxBytes 时从最久没用的删起，直到不超过。items 只包含装好的 runtime；
// info 返回一项的大小和最后使用时间；remove 删除一项，返回 false 时（删除失败或要保留）不计入释放的容量，继续删下一项。
// 返回删掉的项。
func EvictLRU[T any](items []T, info func(T) (size int64, lastUsed time.Time), maxBytes int64, remove func(T) bool) []T {
	var total int64
	for _, it := range items {
		size, _ := info(it)
		total += size
	}
	order := slices.Clone(items)
	slices.SortStableFunc(order, func(a, b T) int {
		_, ta := info(a)
		_, tb := info(b)
		return ta.Compare(tb)
	})
	var removed []T
	for _, it := range order {
		if total <= maxBytes {
			break
		}
		if remove(it) {
			size, _ := info(it)
			total -= size
			removed = append(removed, it)
		}
	}
	return removed
}
