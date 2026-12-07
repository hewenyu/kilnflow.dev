-- 移除外部设计文档（Outline）集成：设计文档放在仓库的 docs/spec/ 中，AI 任务直接从检出读取，Server 不再绑定、冻结或
-- 同步外部文档。删除 0036–0041 建立、至今仍在的表、序列、索引和列，以及「待拍板」清单同步的表与唤醒记录。
--
-- 已有数据的处理：
--   - 绑定的 API token、待决策清单的写 token（密文）随表删除，不再保存外部文档凭据；
--   - 工作项与审计请求的文档快照、冻结标记、依据记录随表 / 列删除；任务 spec 中残留的文档字段不再被读取；
--   - 「待拍板」清单的同步记录（dev_decision_syncs）删除；交付报告中的决策记录（dev_reports）和 PR 正文不受影响；
--   - 没有完成的「待拍板」唤醒记录（outbox kind = decision_inbox.wake，pending 和 dead）删除：待处理的会变成没有处理者的
--     死信，已是死信的重试后也没有处理者；已完成的留给 outbox 的保留期清理；
--   - 因"无法拉取设计文档"受阻的 AI 开发工作项仍是 blocked（可以人工重试的已知状态），原因改为说明这个前提已经不存在。

-- 「待拍板」清单同步
DELETE FROM outbox WHERE kind = 'decision_inbox.wake' AND state <> 'done';
DROP TABLE IF EXISTS dev_decision_syncs;
DROP TABLE IF EXISTS repo_decision_docs;
DROP SEQUENCE IF EXISTS repo_decision_docs_generation_seq;

-- 审计请求的文档依据（列上的约束和索引随列删除，这里显式写出便于核对）
ALTER TABLE ai_review_requests
  DROP CONSTRAINT IF EXISTS ai_review_docs_source,
  DROP CONSTRAINT IF EXISTS ai_review_docs_digest;
DROP INDEX IF EXISTS ai_review_requests_doc_set;
DROP INDEX IF EXISTS ai_review_requests_doc_work_item;
ALTER TABLE ai_review_requests
  DROP COLUMN IF EXISTS doc_snapshot_set_id,
  DROP COLUMN IF EXISTS docs_source,
  DROP COLUMN IF EXISTS docs_manifest_digest;

-- 文档快照
DROP TABLE IF EXISTS doc_snapshot_docs;
DROP TABLE IF EXISTS doc_snapshot_sets;
DROP TABLE IF EXISTS work_item_doc_snapshots;
DROP TABLE IF EXISTS work_item_doc_freezes;

-- 仓库的文档绑定
DROP TABLE IF EXISTS repo_doc_bindings;
DROP SEQUENCE IF EXISTS repo_doc_bindings_generation_seq;

-- 因拉取设计文档失败受阻的工作项：前提已经不存在，人工重试即可继续。
UPDATE dev_work_items
SET reason = '外部设计文档集成已移除，之前"无法拉取设计文档"的受阻原因不再适用：重试这个工作项即可继续',
    updated_at = now()
WHERE state = 'blocked' AND reason LIKE '无法拉取设计文档：%';
