package db_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestMigrate_DropLegacyAI(t *testing.T) {
	t.Parallel()
	u := databaseAt(t, 49)

	exec(t, u, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (42, 1, 1, 'alice', 'demo', 'https://github.com/alice/demo.git')`)
	exec(t, u, `INSERT INTO runners (id, name, kind, public_key) VALUES (1, 'ci-1', 'ci', '\x01'), (2, 'ai-1', 'ai', '\x02')`)
	exec(t, u, `INSERT INTO auth_nonces (runner_id, nonce) VALUES (1, 'n-ci'), (2, 'n-ai')`)
	exec(t, u, `INSERT INTO enrollment_tokens (token_hash, pool, kind, role, expires_at) VALUES ('h-ci', 'default', 'ci', '', now() + interval '1 hour'), ('h-ai', 'default', 'ai', 'review', now() + interval '1 hour')`)
	exec(t, u, `INSERT INTO outbox (dedupe_key, kind, payload, state) VALUES ('k-ai-p', 'ai.pr_review', '{}', 'pending'), ('k-ai-d', 'ai.pr_review', '{}', 'done'), ('k-ci', 'checkrun.sync', '{}', 'pending')`)
	exec(t, u, `INSERT INTO auto_tags (repo_id, sha, pr_number, merged_by, source, state, tag, work_item_id) VALUES (42, 'bbbb', 9, 'alice', 'webhook', 'planned', 'v1.0.1', 123)`)

	exec(t, u, `INSERT INTO ai_requests (id, type, repo_id, event, ref, sha, family_id, state) VALUES (10, 'review', 42, 'pull_request', 'refs/pull/1/head', 'aaaa', 10, 'active')`)
	exec(t, u, `INSERT INTO ai_tasks (id, request_id, key, type, platforms, agent, display_name, spec, state, timeout_minutes) VALUES (20, 10, 'k', 'review', '{linux/amd64}', 'codex', 'codex', '{}', 'running', 30)`)
	exec(t, u, `INSERT INTO ai_attempts (id, task_id, epoch, runner_id, acquire_request_id) VALUES (30, 20, 1, 2, 'req-1')`)
	exec(t, u, `UPDATE ai_tasks SET current_attempt_id = 30 WHERE id = 20`)

	exec(t, u, `INSERT INTO ai_mcp_principals (id, subject, name, token_hash) VALUES (1, 'sub-1', 'codex', '\x11')`)
	exec(t, u, `INSERT INTO ai_cloud_tasks (id, repo_id, repo_name, mode, head_sha, dedupe_key, trigger_mode, requested_policy, scope_ref, policy_ref, state) VALUES (100, 42, 'alice/demo', 'pr_diff', 'aaaa', 'dk-1', 'parallel', '{}', 's', 'p', 'running')`)
	exec(t, u, `INSERT INTO ai_cloud_attempts (id, task_id, epoch, ready_gen, principal_id, idempotency_key, correlation_id, environment_id, scope_ref, policy_ref, policy_snapshot, task_brief, task_brief_digest, phase, bind_deadline) VALUES (200, 100, 1, 1, 1, 'ik-1', 'cid-1', 'env-1', 's', 'p', '{}', 'brief', 'sha256:00', 'running', now() + interval '5 minutes')`)
	exec(t, u, `UPDATE ai_cloud_tasks SET current_attempt_id = 200 WHERE id = 100`)

	pool := open(t, u)
	ctx := t.Context()

	dropped := []string{
		"ai_runners", "ai_runner_agents", "ai_repo_state", "ai_requests", "ai_tasks", "ai_attempts",
		"ai_reviews", "ai_review_requests", "ai_dev_requests",
		"dev_pool", "dev_issue_skips", "dev_work_items", "dev_work_item_issues",
		"dev_pull_origins", "dev_pull_origin_checks", "dev_branches", "dev_comments", "dev_offers", "dev_reports",
		"ai_mcp_principals", "ai_mcp_oauth_clients", "ai_mcp_oauth_codes", "ai_mcp_tokens",
		"ai_mcp_verified_callbacks", "ai_mcp_subscriptions", "ai_mcp_deliveries",
		"ai_cloud_tasks", "ai_cloud_attempts", "ai_cloud_acquire_refs", "ai_cloud_uploads",
	}
	for _, tbl := range dropped {
		if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.tables WHERE table_schema='public' AND table_name='`+tbl+`'`); got != "0" {
			t.Errorf("迁移后表 %s 仍存在", tbl)
		}
	}

	if got := queryString(t, pool, `SELECT string_agg(name, ',' ORDER BY id) FROM runners`); got != "ci-1" {
		t.Errorf("runners = %q，期望仅保留 ci-1", got)
	}
	if got := queryString(t, pool, `SELECT string_agg(nonce, ',' ORDER BY nonce) FROM auth_nonces`); got != "n-ci" {
		t.Errorf("auth_nonces = %q，期望仅保留 n-ci", got)
	}
	if got := queryString(t, pool, `SELECT string_agg(token_hash, ',' ORDER BY token_hash) FROM enrollment_tokens`); got != "h-ci" {
		t.Errorf("enrollment_tokens = %q，期望仅保留 h-ci", got)
	}
	if got := queryString(t, pool, `SELECT string_agg(dedupe_key, ',' ORDER BY dedupe_key) FROM outbox`); got != "k-ai-d,k-ci" {
		t.Errorf("outbox = %q，期望删除未完成的 AI 投递并保留 done 与 CI", got)
	}
	if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.columns WHERE table_name='enrollment_tokens' AND column_name='role'`); got != "0" {
		t.Errorf("enrollment_tokens.role 仍存在")
	}
	if got := queryString(t, pool, `SELECT count(*)::text FROM information_schema.columns WHERE table_name='auto_tags' AND column_name='work_item_id'`); got != "0" {
		t.Errorf("auto_tags.work_item_id 仍存在")
	}
	if got := queryString(t, pool, `SELECT tag || ':' || state FROM auto_tags WHERE repo_id=42 AND sha='bbbb'`); got != "v1.0.1:planned" {
		t.Errorf("auto_tags 数据未保留：%q", got)
	}

	for name, sql := range map[string]string{
		"runners":           `INSERT INTO runners (name, kind, public_key) VALUES ('bad', 'ai', '\x03')`,
		"enrollment_tokens": `INSERT INTO enrollment_tokens (token_hash, pool, kind, expires_at) VALUES ('h-bad', 'default', 'ai', now() + interval '1 hour')`,
	} {
		_, err := pool.Exec(ctx, sql)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("%s 应拒绝 kind='ai'，实际 %v", name, err)
		}
	}
}
