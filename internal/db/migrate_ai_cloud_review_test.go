package db_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestMigrate_AICloudReview(t *testing.T) {
	t.Parallel()
	u := databaseAt(t, 50)
	exec(t, u, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (7, 1, 1, 'alice', 'demo', 'https://github.com/alice/demo.git')`)

	pool := open(t, u)
	ctx := t.Context()

	want := []string{
		"ai_cloud_oauth_clients",
		"ai_cloud_oauth_grants",
		"ai_cloud_subscriptions",
		"ai_review_runs",
		"ai_review_attempts",
	}
	for _, tbl := range want {
		if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.tables WHERE table_schema='public' AND table_name='`+tbl+`'`); got != "1" {
			t.Errorf("迁移后缺少表 %s", tbl)
		}
	}

	exec(t, u, `INSERT INTO ai_review_runs (id, repo_id, repo_name, head_sha, state) VALUES (1, 7, 'alice/demo', 'abc', 'running')`)
	exec(t, u, `INSERT INTO ai_review_attempts (id, run_id, number, epoch, phase, bind_deadline, execution_deadline) VALUES (10, 1, 1, 1, 'running', now() + interval '5 minute', now() + interval '1 hour')`)
	exec(t, u, `UPDATE ai_review_runs SET current_attempt_id = 10 WHERE id = 1`)

	for name, sql := range map[string]string{
		"非法 run 状态":       `INSERT INTO ai_review_runs (repo_id, repo_name, head_sha, state) VALUES (7, 'alice/demo', 'def', 'bogus')`,
		"非法 trigger_mode": `INSERT INTO ai_review_runs (repo_id, repo_name, head_sha, trigger_mode, state) VALUES (7, 'alice/demo', 'def', 'bogus', 'ready')`,
		"重复 epoch":        `INSERT INTO ai_review_attempts (run_id, number, epoch, phase, bind_deadline, execution_deadline) VALUES (1, 2, 1, 'starting', now(), now())`,
		"非法订阅事件":          `INSERT INTO ai_cloud_subscriptions (id, event_name, callback_url, secret_ciphertext, secret_wrapped_dek) VALUES ('s1', 'bad.event', 'https://example.com/hook', '\x01', '\x02')`,
	} {
		_, err := pool.Exec(ctx, sql)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || (pgErr.Code != "23514" && pgErr.Code != "23505") {
			t.Errorf("%s 应触发约束错误，实际 %v", name, err)
		}
	}
}
