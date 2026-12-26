package store

import (
	"context"
	"maps"

	"github.com/jackc/pgx/v5"
)

// RecordConfigChange 在事务中写配置变更的审计日志（action 为 config.<op>）。
// 写入的内容是 detail 加上 "op": op。
func RecordConfigChange(ctx context.Context, tx pgx.Tx, actor, op string, detail map[string]any) error {
	change := make(map[string]any, len(detail)+1)
	maps.Copy(change, detail)
	change["op"] = op
	return Audit(ctx, tx, actor, "config."+op, change)
}

// Audit 写一条审计日志。
func Audit(ctx context.Context, q Execer, actor, action string, detail any) error {
	_, err := q.Exec(ctx, `INSERT INTO audit_log (actor, action, detail) VALUES ($1,$2,$3)`, actor, action, MustJSON(detail))
	return err
}
