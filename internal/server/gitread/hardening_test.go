package gitread

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedCacheFIFOBytesAndInflightDedup(t *testing.T) {
	t.Parallel()
	c := newBoundedCache(2, 10, func(b []byte) int { return len(b) })
	c.Put("a", []byte("1234"))
	c.Put("b", []byte("5678"))
	c.Put("c", []byte("90"))
	if _, ok := c.Get("a"); ok {
		t.Fatal("FIFO 达到数量上限 2 时应先淘汰最早写入的 a")
	}
	if _, ok := c.Get("b"); !ok {
		t.Fatal("b 仍应保留")
	}
	c.Put("d", []byte("123456"))
	if _, ok := c.Get("b"); ok {
		t.Fatal("超过字节上限 10 时应继续淘汰最早的 b")
	}
	if _, ok := c.Get("d"); !ok {
		t.Fatal("d 应保留")
	}

	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := c.getOrLoad(t.Context(), "same", func(context.Context) ([]byte, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond)
				return []byte("ok"), nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("并发请求同一个 key 应只回源 1 次，实际 %d", calls.Load())
	}
}
