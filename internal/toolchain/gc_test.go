package toolchain

import (
	"slices"
	"testing"
	"time"
)

func TestExpiresAt(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	tempRetention := 12 * time.Hour
	if got := ExpiresAt(".tmp-x", now, tempRetention); !got.Equal(now.Add(tempRetention)) {
		t.Errorf("安装残留到期 = %v，期望 %v", got, now.Add(tempRetention))
	}
	if got := ExpiresAt("abcd", now, tempRetention); !got.Equal(now.Add(Retention)) {
		t.Errorf("runtime 到期 = %v，期望 %v", got, now.Add(Retention))
	}
}

func TestEvictLRU(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	type item struct {
		name string
		size int64
		used time.Time
	}
	items := []item{
		{name: "stuck", size: 400, used: now.Add(-4 * time.Hour)},
		{name: "old", size: 400, used: now.Add(-3 * time.Hour)},
		{name: "mid", size: 400, used: now.Add(-2 * time.Hour)},
		{name: "new", size: 400, used: now.Add(-time.Hour)},
	}
	removed := EvictLRU(items, func(it item) (int64, time.Time) { return it.size, it.used }, 1000, func(it item) bool {
		return it.name != "stuck"
	})
	var names []string
	for _, it := range removed {
		names = append(names, it.name)
	}
	if want := []string{"old", "mid"}; !slices.Equal(names, want) {
		t.Errorf("回收 = %v，期望 %v", names, want)
	}
}
