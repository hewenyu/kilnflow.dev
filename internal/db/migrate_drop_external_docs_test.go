package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dropExternalDocsVersion 是移除外部设计文档集成的迁移（0047_drop_external_docs.sql）。
const dropExternalDocsVersion = 47

// docsBlockedReason 是因拉取设计文档失败受阻的工作项在迁移前记下的原因（前缀与 aidev 当时写入的相同）。
const docsBlockedReason = "无法拉取设计文档：文档系统返回 401"

// TestMigrate_DropExternalDocs：0047 在带有文档绑定、快照、依据和「待拍板」同步数据的库上干净升级：相关的表、序列、
// 索引和列全部删除；审计请求、工作项、交付报告和其他 outbox 记录保留；因拉取文档失败受阻的工作项仍是 blocked，
// 原因改为说明前提已经不存在，其他工作项不动。
func TestMigrate_DropExternalDocs(t *testing.T) {
	t.Parallel()
	u := databaseAt(t, dropExternalDocsVersion)
	exec(t, u, `
INSERT INTO repos (id, installation_id, owner_id, owner, name, default_branch, clone_url)
VALUES (42, 1, 1, 'alice', 'demo', 'main', '');

INSERT INTO ai_requests (id, type, repo_id, event, ref, sha, family_id, state)
VALUES (1, 'review', 42, 'pull_request', 'refs/pull/7/head', 'a', 1, 'succeeded'),
       (2, 'develop', 42, 'manual', 'refs/heads/main', 'b', 2, 'succeeded'),
       (3, 'review', 42, 'pull_request', 'refs/pull/8/head', 'c', 3, 'succeeded');
INSERT INTO ai_tasks (id, request_id, key, type, platforms, agent, display_name, spec, state, timeout_minutes)
VALUES (2, 2, 'develop', 'develop', '{macos-arm64}', 'codex', '开发', '{"docs":[{"id":"d1","title":"t","revision":1}]}', 'succeeded', 60);
INSERT INTO ai_attempts (id, task_id, epoch, runner_name, acquire_request_id)
VALUES (1, 2, 1, 'node', 'acq1'), (2, 2, 2, 'node', 'acq2'), (3, 2, 3, 'node', 'acq3');

INSERT INTO dev_work_items (id, repo_id, state, base_ref, base_sha, max_fix_rounds, agent, claim_attempt_id, reason)
VALUES (8, 42, 'blocked', 'main', 'a', 2, 'codex', 2, 'Agent 报告受阻：缺少需求'),
       (9, 42, 'developing', 'main', 'a', 2, 'codex', 3, '无法拉取设计文档：仍在开发的工作项不改');
`)
	exec(t, u, `INSERT INTO dev_work_items (id, repo_id, state, base_ref, base_sha, max_fix_rounds, agent, claim_attempt_id, reason)
		VALUES (7, 42, 'blocked', 'main', 'a', 2, 'codex', 1, $1)`, docsBlockedReason)
	exec(t, u, `
INSERT INTO repo_doc_bindings (repo_id, base_url, collection_id, token_ciphertext, token_wrapped_dek, created_by)
VALUES (42, 'https://outline.example.com', 'c1', '\x01', '\x02', 'alice');
INSERT INTO work_item_doc_snapshots (work_item_id, doc_id, title, revision, content_sha256, content, url)
VALUES (7, 'd1', '需求文档', 3, 'sha', '正文', 'https://outline.example.com/doc/d1');
INSERT INTO work_item_doc_freezes (work_item_id, doc_count) VALUES (7, 1);
INSERT INTO doc_snapshot_sets (id, repo_id, provider, base_url, collection_id, binding_generation, doc_count, manifest_digest)
VALUES (5, 42, 'outline', 'https://outline.example.com', 'c1', 1, 1, repeat('a', 64));
INSERT INTO doc_snapshot_docs (snapshot_set_id, doc_id, title, revision, content_sha256, content, url)
VALUES (5, 'd1', '需求文档', 3, repeat('b', 64), '正文', 'https://outline.example.com/doc/d1');

INSERT INTO ai_review_requests (request_id, pr_number, head_ref, base_ref, policy_digest, work_item_id,
  doc_snapshot_set_id, docs_source, docs_manifest_digest)
VALUES (1, 7, 'feat', 'main', 'p1', 7, NULL, 'work_item', repeat('c', 64)),
       (3, 8, 'other', 'main', 'p3', NULL, 5, 'snapshot_set', repeat('a', 64));

INSERT INTO repo_decision_docs (repo_id, base_url, doc_id, collection_id, token_ciphertext, token_wrapped_dek, created_by, updated_by)
VALUES (42, 'https://outline.example.com', '11111111-1111-4111-8111-111111111111', 'c1', '\x01', '\x02', 'alice', 'alice');
INSERT INTO dev_decision_syncs (repo_id, work_item_id, task_id, entry_idx, target_provider, target_base_url, target_doc_id,
  target_collection_id, target_generation, marker, entry_kind, category, report_sha256, payload)
VALUES (42, 7, 2, 0, 'outline', 'https://outline.example.com', '11111111-1111-4111-8111-111111111111', 'c1', 1,
  'kiln-dec:42:wi7:t2:0', 'decision', 'confirmed_decision', repeat('d', 64), '{}');

INSERT INTO outbox (kind, state) VALUES
  ('decision_inbox.wake', 'pending'), ('decision_inbox.wake', 'done'), ('decision_inbox.wake', 'dead'), ('aidev.repo', 'pending');
`)

	pool := open(t, u) // 执行 0047

	for _, tbl := range []string{
		"repo_doc_bindings", "work_item_doc_snapshots", "work_item_doc_freezes", "doc_snapshot_sets", "doc_snapshot_docs",
		"repo_decision_docs", "dev_decision_syncs",
	} {
		if got := queryString(t, pool, `SELECT coalesce(to_regclass($1)::text, '')`, tbl); got != "" {
			t.Errorf("表 %s 应已删除", tbl)
		}
	}
	for _, seq := range []string{"repo_doc_bindings_generation_seq", "repo_decision_docs_generation_seq"} {
		if got := queryString(t, pool, `SELECT coalesce(to_regclass($1)::text, '')`, seq); got != "" {
			t.Errorf("序列 %s 应已删除", seq)
		}
	}
	if got := queryString(t, pool, `SELECT coalesce(string_agg(column_name, ',' ORDER BY column_name), '') FROM information_schema.columns
		WHERE table_name='ai_review_requests' AND column_name IN ('doc_snapshot_set_id', 'docs_source', 'docs_manifest_digest')`); got != "" {
		t.Errorf("ai_review_requests 还有文档依据列：%s", got)
	}
	if got := queryString(t, pool, `SELECT coalesce(string_agg(indexname || ' ' || conname, ','), '') FROM
		(SELECT indexname, '' AS conname FROM pg_indexes WHERE tablename='ai_review_requests' AND indexname LIKE '%doc%'
		 UNION ALL SELECT '', conname FROM pg_constraint WHERE conrelid='ai_review_requests'::regclass AND conname LIKE '%docs%') x`); got != "" {
		t.Errorf("ai_review_requests 还有文档依据的索引或约束：%s", got)
	}

	// 审计请求本身与工作项关联保留。
	if got := queryString(t, pool, `SELECT string_agg(request_id || ':' || coalesce(work_item_id::text, '-') || ':' || policy_digest, ','
		ORDER BY request_id) FROM ai_review_requests`); got != "1:7:p1,3:-:p3" {
		t.Errorf("审计请求 = %s", got)
	}

	assertWorkItem(t, pool, 7, "blocked", func(reason string) bool {
		return reason != docsBlockedReason && strings.Contains(reason, "已移除") && strings.Contains(reason, "重试")
	})
	assertWorkItem(t, pool, 8, "blocked", func(reason string) bool { return reason == "Agent 报告受阻：缺少需求" })
	assertWorkItem(t, pool, 9, "developing", func(reason string) bool { return reason == "无法拉取设计文档：仍在开发的工作项不改" })

	// 删除没有完成（pending、dead）的「待拍板」唤醒；已完成的历史和其他类型的记录不动。
	if got := queryString(t, pool, `SELECT string_agg(kind || ':' || state, ',' ORDER BY id) FROM outbox`); got != "decision_inbox.wake:done,aidev.repo:pending" {
		t.Errorf("outbox = %s", got)
	}
	// 任务 spec 原样保留（残留的文档字段不再被读取，但不改写历史输入）。
	if got := queryString(t, pool, `SELECT spec->'docs'->0->>'id' FROM ai_tasks WHERE id=2`); got != "d1" {
		t.Errorf("任务 spec 被改写：%s", got)
	}
}

// assertWorkItem 断言工作项的状态，并用 reasonOK 检查原因。
func assertWorkItem(t *testing.T, pool *pgxpool.Pool, id int64, state string, reasonOK func(string) bool) {
	t.Helper()
	var gotState, reason string
	if err := pool.QueryRow(t.Context(), `SELECT state, reason FROM dev_work_items WHERE id=$1`, id).Scan(&gotState, &reason); err != nil {
		t.Fatal(err)
	}
	if gotState != state || !reasonOK(reason) {
		t.Errorf("工作项 #%d：状态 %s、原因 %q", id, gotState, reason)
	}
}
