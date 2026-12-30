package outbox

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// outbox 记录的查看与手动重试（CLI 和 Dashboard 使用）。

// ErrNotFound 表示要重试的 outbox 记录不存在。
var ErrNotFound = errors.New("outbox 记录不存在")

// ErrNotRetryable 表示 outbox 记录已经完成，不能重试。
var ErrNotRetryable = errors.New("已完成的 outbox 记录不需要重试")

// Item 是一条 outbox 记录的摘要。
type Item struct {
	ID        int64
	DedupeKey string
	Kind      string
	State     string
	Attempts  int32
	LastError string
	UpdatedAt time.Time
}

const itemCols = `id, coalesce(dedupe_key,''), kind, state, attempts, coalesce(last_error,''), updated_at`

// List 返回状态在 states 中的 outbox 记录，按 ID 倒序，最多 limit 条。
func List(ctx context.Context, q store.Querier, states []string, limit int) ([]*Item, error) {
	var hasPending, hasDead, hasOther bool
	for _, st := range states {
		switch st {
		case store.OutboxPending:
			hasPending = true
		case store.OutboxDead:
			hasDead = true
		default:
			hasOther = true
		}
	}
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case !hasOther && hasPending && !hasDead:
		rows, err = q.Query(ctx, `SELECT `+itemCols+` FROM outbox WHERE state='pending' ORDER BY id DESC LIMIT $1`, limit)
	case !hasOther && !hasPending && hasDead:
		rows, err = q.Query(ctx, `SELECT `+itemCols+` FROM outbox WHERE state='dead' ORDER BY id DESC LIMIT $1`, limit)
	case !hasOther && hasPending && hasDead:
		rows, err = q.Query(ctx, `(SELECT `+itemCols+` FROM outbox WHERE state='pending' ORDER BY id DESC LIMIT $1)
			UNION ALL
			(SELECT `+itemCols+` FROM outbox WHERE state='dead' ORDER BY id DESC LIMIT $1)
			ORDER BY id DESC LIMIT $1`, limit)
	default:
		rows, err = q.Query(ctx, `SELECT `+itemCols+` FROM outbox WHERE state = ANY($1) ORDER BY id DESC LIMIT $2`, states, limit)
	}
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[Item])
}

// Retry 把 dead/pending 的 outbox 记录重新排队（清零重试次数与旧错误，立即投递）。记录不存在返回 ErrNotFound，已完成返回 ErrNotRetryable。
// 在调用方的事务中执行；投递 worker 由调用方在提交后唤醒。
func Retry(ctx context.Context, tx pgx.Tx, id int64) error {
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM outbox WHERE id=$1 FOR UPDATE`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if state == store.OutboxDone {
		return ErrNotRetryable
	}
	_, err = tx.Exec(ctx, `UPDATE outbox SET state=$2, attempts=0, last_error=NULL, next_attempt_at=now(), updated_at=now() WHERE id=$1`,
		id, store.OutboxPending)
	return err
}
