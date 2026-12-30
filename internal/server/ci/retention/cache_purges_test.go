package retention

import (
	"testing"
	"time"
)

func TestCollectPrunesExcessTerminalCachePurges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.exec(`INSERT INTO runners (id, name, public_key) VALUES (2, 'linux-2', '\x01')`)

	oldTime := time.Now().UTC().Add(-9 * 24 * time.Hour)
	recentTime := time.Now().UTC().Add(-1 * time.Hour)

	// Runner 1：
	// - 第 1 条是最老的 pending（排名 > 20）：必须保留，永不删除 pending。
	var oldPendingID int64
	h.scan(`INSERT INTO runner_cache_purges (runner_id, state, created_at) VALUES (1, 'pending', $1) RETURNING id`, &oldPendingID, oldTime)
	// - 紧随其后 25 条已过期的 done（其中最老的 7 条落在排名 > 20，另外 1 条 done_at 为 NULL 回退 created_at）。
	for i := range 25 {
		if i == 0 {
			h.exec(`INSERT INTO runner_cache_purges (runner_id, state, created_at, done_at) VALUES (1, 'done', $1, NULL)`, oldTime)
			continue
		}
		h.exec(`INSERT INTO runner_cache_purges (runner_id, state, created_at, done_at) VALUES (1, 'done', $1, $1)`, oldTime)
	}
	// - 最新 2 条保留期内的 done：应保留，且计入每机最新 20 条配额。
	for range 2 {
		h.exec(`INSERT INTO runner_cache_purges (runner_id, state, created_at, done_at) VALUES (1, 'done', $1, $1)`, recentTime)
	}

	// Runner 2：共 15 条过期 done（<= 20），全部保留。
	for range 15 {
		h.exec(`INSERT INTO runner_cache_purges (runner_id, state, created_at, done_at) VALUES (2, 'done', $1, $1)`, oldTime)
	}

	// Runner 3：共 22 条保留期内 done（> 20 但未过期），全部保留。
	h.exec(`INSERT INTO runners (id, name, public_key) VALUES (3, 'linux-3', '\x02')`)
	for range 22 {
		h.exec(`INSERT INTO runner_cache_purges (runner_id, state, created_at, done_at) VALUES (3, 'done', $1, $1)`, recentTime)
	}

	// Runner 1 总计 28 条（1 pending + 25 old done + 2 recent done）：
	// 最新 20 条全部保留（2 recent done + 18 old done）；
	// 超出 20 条的 8 条里，7 条是过期 done（被删），1 条是 oldPendingID（保留）。
	res := h.collect()
	if res.CachePurges != 7 {
		t.Fatalf("清理超额缓存清理记录数 = %d，期望 7", res.CachePurges)
	}
	if res.empty() {
		t.Fatal("清理了 cache_purges 时 Result.empty() 应为 false")
	}

	var r1Left, r2Left, r3Left, pendingLeft int
	h.scan(`SELECT count(*) FROM runner_cache_purges WHERE runner_id = 1`, &r1Left)
	h.scan(`SELECT count(*) FROM runner_cache_purges WHERE runner_id = 2`, &r2Left)
	h.scan(`SELECT count(*) FROM runner_cache_purges WHERE runner_id = 3`, &r3Left)
	h.scan(`SELECT count(*) FROM runner_cache_purges WHERE id = $1 AND state = 'pending'`, &pendingLeft, oldPendingID)
	if r1Left != 21 || r2Left != 15 || r3Left != 22 || pendingLeft != 1 {
		t.Fatalf("剩余记录数异常：runner1=%d(期望 21) runner2=%d(期望 15) runner3=%d(期望 22) oldPending=%d(期望 1)", r1Left, r2Left, r3Left, pendingLeft)
	}

	// 再次清理不应重复删除。
	if res2 := h.collect(); res2.CachePurges != 0 {
		t.Fatalf("二次清理不应再删除：%+v", res2)
	}
}
