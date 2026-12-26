package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/migrations"
)

const autoTagDevOriginVersion = 43

func TestMigrate_AutoTagDevOrigin(t *testing.T) {
	t.Parallel()
	u := databaseAt(t, autoTagDevOriginVersion)
	exec(t, u, `INSERT INTO auto_tags (repo_id, sha, pr_number, merged_by, source, state, tag)
		VALUES (42, 'aaaa', 7, 'alice', 'webhook', 'tagged', 'v1.0.0')`)
	body, err := migrations.FS.ReadFile("0043_autotag_dev_origin.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, u, string(body))
	exec(t, u, `INSERT INTO schema_migrations (version, name) VALUES ($1, '0043_autotag_dev_origin.sql')`, autoTagDevOriginVersion)

	at43, err := pgxpool.New(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	defer at43.Close()

	var head, base, state string
	var bot bool
	if err := at43.QueryRow(t.Context(), `SELECT head_ref, base_ref, sender_is_bot, state FROM auto_tags WHERE repo_id=42 AND sha='aaaa'`).
		Scan(&head, &base, &bot, &state); err != nil {
		t.Fatal(err)
	}
	if head != "" || base != "" || bot || state != "tagged" {
		t.Fatalf("旧记录 = head %q base %q bot %v state %q", head, base, bot, state)
	}
	if got := queryString(t, at43, `SELECT string_agg(column_name || ':' || is_nullable, ',' ORDER BY column_name)
		FROM information_schema.columns WHERE table_name='auto_tags'
		AND column_name IN ('head_ref','base_ref','sender_is_bot')`); got != "base_ref:NO,head_ref:NO,sender_is_bot:NO" {
		t.Fatalf("列的可空性 = %s", got)
	}

	pool := open(t, u)
	if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.columns WHERE table_name='auto_tags' AND column_name='head_ref'`); got != "0" {
		t.Fatalf("最新迁移后 auto_tags.head_ref 应已删除：%s", got)
	}
}
