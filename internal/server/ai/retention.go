package ai

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// AI 的过程数据清理（保留策略，PLAN #10.3、#30.1、#33.10）：结束超过保留期的请求删除各次 attempt 的日志、清空执行关联
// （Orca 的 runtime / run / dispatch / worktree 和进度），记下 purged_at；AI 开发的候选快照（领取时核对用的过程数据）在执行
// 结束、超过保留期后删除，还在执行的仍要按它核对领取。结果（状态、原因、报告、交付、结果摘要）长期保留。由组装层注册到
// 保留策略的 Collector（retention.Purger）。

// purgeBatch 是每次读取的待清理请求数。
const purgeBatch = 100

// Purge 清理结束时间早于 cutoff 的 AI 过程数据。
func (c *Core) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	out := map[string]int64{}
	var errs []error
	var after int64
	for ctx.Err() == nil {
		ids, err := store.QueryIDs(ctx, c.db, `SELECT id FROM ai_requests WHERE finished_at IS NOT NULL AND purged_at IS NULL AND finished_at < $1
			AND id > $2 ORDER BY id LIMIT $3`, cutoff, after, purgeBatch)
		if err != nil {
			errs = append(errs, fmt.Errorf("读取待清理的 AI 请求：%w", err))
			break
		}
		for _, id := range ids {
			p, err := c.purgeRequest(ctx, id)
			if err != nil {
				errs = append(errs, fmt.Errorf("清理 AI 请求 #%d：%w", id, err))
				continue
			}
			out["ai_requests"]++
			out["ai_logs"] += p.logs
			out["ai_orca"] += p.orca
		}
		if len(ids) < purgeBatch {
			break
		}
		after = ids[len(ids)-1]
	}
	tag, err := c.db.Exec(ctx, `DELETE FROM dev_offers o WHERE o.updated_at < $1
		AND NOT EXISTS (SELECT 1 FROM ai_attempts a WHERE a.id=o.attempt_id AND a.finished_at IS NULL)`, cutoff)
	if err != nil {
		errs = append(errs, fmt.Errorf("清理 AI 开发的候选快照：%w", err))
	} else {
		out["dev_offers"] = tag.RowsAffected()
	}
	return out, errors.Join(errs...)
}

// purged 是一个请求清掉的过程数据数量。
type purged struct {
	// logs 是删掉的日志数（每删除一个 attempt 的日志加一）。
	logs int64
	// orca 是清空执行关联和进度的 attempt 数。
	orca int64
}

// purgeRequest 在一个事务中删除请求的各次 attempt 的日志、清空它们的执行关联（orca、progress，都是过程数据，PLAN #33.1 O5、
// #33.10），并记下 purged_at。结果（outcome、error_class、message、result_digest、结果本身、时间和状态）保留。
func (c *Core) purgeRequest(ctx context.Context, id int64) (purged, error) {
	out := purged{}
	err := c.db.Tx(ctx, func(tx pgx.Tx) error {
		out = purged{}
		ids, err := store.QueryIDs(ctx, tx, `SELECT a.id FROM ai_attempts a JOIN ai_tasks t ON t.id=a.task_id WHERE t.request_id=$1`, id)
		if err != nil {
			return err
		}
		for _, aid := range ids {
			if err := c.logs.Delete(aid); err != nil {
				return err
			}
			out.logs++
		}
		// 执行关联和进度是过程数据：清成空对象，保留结果和结果摘要（同一次 Complete 的重放仍按摘要识别）。已经被标记
		// purged 的旧请求不会再次清理（purged_at 非空），但 orca 是本次新增的列、默认 '{}'，现有数据中没有需要补清理的行。
		tag, err := tx.Exec(ctx, `UPDATE ai_attempts SET orca='{}', progress='{}'
			WHERE task_id IN (SELECT id FROM ai_tasks WHERE request_id=$1) AND (orca<>'{}' OR progress IS DISTINCT FROM '{}')`, id)
		if err != nil {
			return err
		}
		out.orca = tag.RowsAffected()
		_, err = tx.Exec(ctx, `UPDATE ai_requests SET purged_at=now() WHERE id=$1`, id)
		return err
	})
	return out, err
}
