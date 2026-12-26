package store

import (
	"errors"
	"maps"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

// auditRow 是 audit_log 中的一行。
type auditRow struct {
	Actor, Action string
	Detail        map[string]any
}

func readAudit(t *testing.T, db *DB) []auditRow {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT actor, action, detail FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[auditRow])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecordConfigChange(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	detail := map[string]any{"scope": "alice/app", "name": "TOKEN"}
	original := maps.Clone(detail)
	err := db.Tx(t.Context(), func(tx pgx.Tx) error {
		return RecordConfigChange(t.Context(), tx, "admin", "secret.set", detail)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(detail, original) {
		t.Errorf("不应修改调用方的 detail：%v", detail)
	}
	want := map[string]any{"scope": "alice/app", "name": "TOKEN", "op": "secret.set"}
	audit := readAudit(t, db)
	wantAudit := []auditRow{{Actor: "admin", Action: "config.secret.set", Detail: want}}
	if !reflect.DeepEqual(audit, wantAudit) {
		t.Errorf("audit_log = %+v，应为 %+v", audit, wantAudit)
	}
}

// detail 为 nil 时记录中只有 op。
func TestRecordConfigChange_NilDetail(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	if err := db.Tx(t.Context(), func(tx pgx.Tx) error {
		return RecordConfigChange(t.Context(), tx, "cli", "env.delete", nil)
	}); err != nil {
		t.Fatal(err)
	}
	audit := readAudit(t, db)
	if len(audit) != 1 || !reflect.DeepEqual(audit[0].Detail, map[string]any{"op": "env.delete"}) {
		t.Fatalf("audit_log = %+v", audit)
	}
}

// 事务回滚时审计日志不留下。
func TestRecordConfigChange_RolledBackWithTx(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	errAbort := errors.New("后续写入失败")
	err := db.Tx(t.Context(), func(tx pgx.Tx) error {
		if err := RecordConfigChange(t.Context(), tx, "admin", "var.set", map[string]any{"name": "X"}); err != nil {
			return err
		}
		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("Tx 应返回 f 的错误：%v", err)
	}
	if len(readAudit(t, db)) != 0 {
		t.Fatalf("回滚后不应留下记录：audit_log %v", readAudit(t, db))
	}
}

func TestAudit(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	type detail struct {
		RunID int64  `json:"run_id"`
		Mode  string `json:"mode"`
	}
	// 可以直接写在连接池上，也可以写在事务中
	if err := Audit(t.Context(), db, "alice", "run.rerun", detail{RunID: 7, Mode: "failed"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(t.Context(), func(tx pgx.Tx) error {
		return Audit(t.Context(), tx, "bob", "runner.revoke", map[string]any{})
	}); err != nil {
		t.Fatal(err)
	}
	want := []auditRow{
		{Actor: "alice", Action: "run.rerun", Detail: map[string]any{"run_id": float64(7), "mode": "failed"}},
		{Actor: "bob", Action: "runner.revoke", Detail: map[string]any{}},
	}
	if got := readAudit(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("audit_log = %+v，应为 %+v", got, want)
	}
}
