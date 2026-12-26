package db_test

import "testing"

func TestMigrate_DropAIReview(t *testing.T) {
	t.Parallel()
	u := databaseAt(t, 54)

	exec(t, u, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (42, 1, 1, 'alice', 'demo', 'https://github.com/alice/demo.git')`)
	exec(t, u, `INSERT INTO merge_queue (repo_id, pr_number, head_sha, enqueued_by, state, removal, conflict_base) VALUES (42, 7, 'aaaa', 'github:alice', 'removed', 'conflict_author', 'bbbb')`)
	exec(t, u, `INSERT INTO outbox (dedupe_key, kind, payload, state) VALUES
		('k-check-p', 'ai.check_run', '{}', 'pending'),
		('k-review-p', 'ai.pr_review', '{}', 'pending'),
		('k-hook-p', 'ai.mcp_webhook', '{}', 'pending'),
		('k-review-d', 'ai.pr_review', '{}', 'done'),
		('k-ci-p', 'checkrun.job', '{}', 'pending')`)

	exec(t, u, `INSERT INTO ai_cloud_oauth_clients (client_id, client_name, redirect_uris) VALUES ('c1', 'codex', '{https://example.com/cb}')`)
	exec(t, u, `INSERT INTO ai_cloud_oauth_grants (client_id) VALUES ('c1')`)
	exec(t, u, `INSERT INTO ai_cloud_subscriptions (id, event_name, callback_url, secret_ciphertext, secret_wrapped_dek) VALUES ('s1', 'review.ready', 'https://example.com/hook', '\x01', '\x02')`)
	exec(t, u, `INSERT INTO ai_review_runs (id, repo_id, repo_name, head_sha, state) VALUES (10, 42, 'alice/demo', 'aaaa', 'running')`)
	exec(t, u, `INSERT INTO ai_review_attempts (id, run_id, number, epoch, phase, bind_deadline, execution_deadline) VALUES (20, 10, 1, 1, 'running', now() + interval '5 minutes', now() + interval '30 minutes')`)
	exec(t, u, `UPDATE ai_review_runs SET current_attempt_id = 20 WHERE id = 10`)

	pool := open(t, u)

	dropped := []string{
		"ai_review_attempts",
		"ai_review_runs",
		"ai_cloud_subscriptions",
		"ai_cloud_oauth_grants",
		"ai_cloud_oauth_clients",
	}
	for _, tbl := range dropped {
		if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.tables WHERE table_schema='public' AND table_name='`+tbl+`'`); got != "0" {
			t.Errorf("迁移后表 %s 仍存在", tbl)
		}
	}

	if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.columns WHERE table_name='merge_queue' AND column_name='conflict_base'`); got != "0" {
		t.Errorf("merge_queue.conflict_base 仍存在")
	}
	if got := queryString(t, pool, `SELECT pr_number::text || ':' || removal FROM merge_queue WHERE repo_id=42`); got != "7:conflict_author" {
		t.Errorf("merge_queue 数据未保留：%q", got)
	}
	if got := queryString(t, pool, `SELECT string_agg(dedupe_key, ',' ORDER BY dedupe_key) FROM outbox`); got != "k-ci-p,k-review-d" {
		t.Errorf("outbox = %q，期望仅保留 k-ci-p 和 k-review-d", got)
	}
}
