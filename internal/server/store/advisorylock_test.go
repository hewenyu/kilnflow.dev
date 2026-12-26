package store

import (
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
)

// TestTryAdvisoryLock：拿到时互斥（另一条连接拿不到），释放后另一条连接能拿到；没拿到时不返回释放函数。
func TestTryAdvisoryLock(t *testing.T) {
	t.Parallel()
	db := New(pgtest.Pool(t))
	const key = "kiln:test-try-lock"
	ctx := t.Context()
	a, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	unlock, ok, err := TryAdvisoryLock(ctx, a, key)
	if err != nil || !ok || unlock == nil {
		t.Fatalf("第一次应拿到锁：ok=%v err=%v", ok, err)
	}
	b, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	if unlock2, ok, err := TryAdvisoryLock(ctx, b, key); err != nil || ok || unlock2 != nil {
		t.Fatalf("锁被持有时不应拿到：ok=%v 有释放函数=%v err=%v", ok, unlock2 != nil, err)
	}
	if err := unlock(ctx); err != nil {
		t.Fatalf("释放：%v", err)
	}
	unlock2, ok, err := TryAdvisoryLock(ctx, b, key)
	if err != nil || !ok {
		t.Fatalf("释放后应拿到锁：ok=%v err=%v", ok, err)
	}
	if err := unlock2(ctx); err != nil {
		t.Fatalf("第二次释放：%v", err)
	}
}
