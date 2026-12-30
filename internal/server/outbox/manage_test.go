package outbox

import (
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// TestList：按状态筛选，按 ID 倒序，最多 limit 条；摘要包含 dedupe_key、类型、次数和最近的错误。
func TestList(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.exec(`INSERT INTO outbox (dedupe_key, kind, state, attempts, last_error) VALUES
		('a', 'k', 'done', 0, NULL), ('b', 'k', 'dead', 20, 'boom'), ('c', 'k', 'pending', 3, 'later'),
		('d', 'k', 'dead', 20, 'again'), ('e', 'k', 'pending', 1, 'wait')`)
	tests := []struct {
		name   string
		states []string
		limit  int
		want   []string
	}{
		{"只看 dead", []string{store.OutboxDead}, 10, []string{"d", "b"}},
		{"只看 pending", []string{store.OutboxPending}, 10, []string{"e", "c"}},
		{"只看 done", []string{store.OutboxDone}, 10, []string{"a"}},
		{"dead 和 pending 全量", []string{store.OutboxDead, store.OutboxPending}, 10, []string{"e", "d", "c", "b"}},
		{"dead 和 pending 截断按 ID 倒序", []string{store.OutboxPending, store.OutboxDead}, 3, []string{"e", "d", "c"}},
		{"重复状态不去重失败", []string{store.OutboxDead, store.OutboxDead}, 10, []string{"d", "b"}},
		{"混合 done 限制条数", []string{store.OutboxDead, store.OutboxPending, store.OutboxDone}, 2, []string{"e", "d"}},
		{"空状态", nil, 10, nil},
		{"没有匹配", []string{"other"}, 10, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := List(h.ctx, h.db, tt.states, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, it := range items {
				keys = append(keys, it.DedupeKey)
			}
			if !slices.Equal(keys, tt.want) {
				t.Fatalf("List = %v，期望 %v", keys, tt.want)
			}
		})
	}
	items, err := List(h.ctx, h.db, []string{store.OutboxDead}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if it := items[0]; it.Kind != "k" || it.State != store.OutboxDead || it.Attempts != 20 || it.LastError != "again" || it.UpdatedAt.IsZero() {
		t.Fatalf("摘要 = %+v", it)
	}
}

// TestRetry：手动重试把 dead/pending 记录重新排队（pending、清零次数与 last_error、立即投递），之后由 worker 照常投递；
// 记录不存在返回 ErrNotFound，已完成返回 ErrNotRetryable。
func TestRetry(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	n := h.newItem()
	h.enqueue(n)
	key := testKey(n)
	h.exec(`UPDATE outbox SET state='dead', attempts=20, last_error='boom', next_attempt_at=now()+interval '1 day' WHERE dedupe_key=$1`, key)
	id := h.mustRow(key).ID

	h.tx(func(tx pgx.Tx) error { return Retry(h.ctx, tx, id) })
	if r := h.mustRow(key); r.State != store.OutboxPending || r.Attempts != 0 || r.LastError != "" {
		t.Fatalf("重试 dead 后 = %+v，期望 pending、attempts=0、last_error 为空", r)
	}

	// pending 退避中的记录也可手动立即重试并清掉旧错误
	h.exec(`UPDATE outbox SET state='pending', attempts=3, last_error='temp', next_attempt_at=now()+interval '1 hour' WHERE dedupe_key=$1`, key)
	h.tx(func(tx pgx.Tx) error { return Retry(h.ctx, tx, id) })
	if r := h.mustRow(key); r.State != store.OutboxPending || r.Attempts != 0 || r.LastError != "" {
		t.Fatalf("重试 pending 后 = %+v，期望 pending、attempts=0、last_error 为空", r)
	}

	h.deliver()
	if r := h.mustRow(key); r.State != store.OutboxDone {
		t.Fatalf("重试后投递 = %+v，期望 done", r)
	}
	if c := h.checks(testExternalID(n)); c != 1 {
		t.Fatalf("Check Run 有 %d 个，期望 1 个", c)
	}

	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return Retry(h.ctx, tx, id) }); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("重试 done 记录：%v，期望 ErrNotRetryable", err)
	}
	if r := h.mustRow(key); r.State != store.OutboxDone {
		t.Fatalf("拒绝重试后 done 状态不应改变：%+v", r)
	}

	err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return Retry(h.ctx, tx, 987654) })
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("重试不存在的记录：%v，期望 ErrNotFound", err)
	}
}
