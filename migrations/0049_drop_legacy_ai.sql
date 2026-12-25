-- 一次性移除旧 AI 执行节点（Orca / kiln-orca / airunner.v2）、内置 AI 开发（aidev）与 PR #38 Cloud MCP 演练栈的全部 30 张表。
-- 保留零表的 internal/aireport/ 与 .kiln/agent/review.md；CI 与合并领域表保持完整。

DELETE FROM outbox
WHERE kind IN ('ai.checkrun.task', 'ai.checkrun.request', 'ai.pr_review', 'aidev.repo')
  AND state <> 'done';

ALTER TABLE IF EXISTS ai_cloud_tasks DROP CONSTRAINT IF EXISTS ai_cloud_tasks_current_attempt_fkey;
DROP TABLE IF EXISTS ai_cloud_uploads;
DROP TABLE IF EXISTS ai_cloud_acquire_refs;
DROP TABLE IF EXISTS ai_cloud_attempts;
DROP TABLE IF EXISTS ai_cloud_tasks;
DROP TABLE IF EXISTS ai_mcp_deliveries;
DROP TABLE IF EXISTS ai_mcp_subscriptions;
DROP TABLE IF EXISTS ai_mcp_verified_callbacks;
DROP TABLE IF EXISTS ai_mcp_tokens;
DROP TABLE IF EXISTS ai_mcp_oauth_codes;
DROP TABLE IF EXISTS ai_mcp_oauth_clients;
DROP TABLE IF EXISTS ai_mcp_principals;

ALTER TABLE IF EXISTS ai_tasks DROP CONSTRAINT IF EXISTS ai_tasks_current_attempt;
DROP TABLE IF EXISTS ai_review_requests;
DROP TABLE IF EXISTS ai_dev_requests;
DROP TABLE IF EXISTS ai_reviews;
DROP TABLE IF EXISTS dev_reports;
DROP TABLE IF EXISTS dev_offers;
DROP TABLE IF EXISTS dev_comments;
DROP TABLE IF EXISTS dev_branches;
DROP TABLE IF EXISTS dev_work_item_issues;
DROP TABLE IF EXISTS dev_pull_origin_checks;
DROP TABLE IF EXISTS dev_pull_origins;
DROP TABLE IF EXISTS dev_work_items;
DROP TABLE IF EXISTS dev_pool;
DROP TABLE IF EXISTS dev_issue_skips;
DROP TABLE IF EXISTS ai_attempts;
DROP TABLE IF EXISTS ai_tasks;
DROP TABLE IF EXISTS ai_requests;
DROP TABLE IF EXISTS ai_repo_state;
DROP TABLE IF EXISTS ai_runner_agents;
DROP TABLE IF EXISTS ai_runners;

DELETE FROM auth_nonces WHERE runner_id IN (SELECT id FROM runners WHERE kind = 'ai');
DELETE FROM enrollment_tokens WHERE kind = 'ai';
DELETE FROM runners WHERE kind = 'ai';

ALTER TABLE enrollment_tokens
  DROP CONSTRAINT IF EXISTS enrollment_tokens_role,
  DROP COLUMN IF EXISTS role,
  DROP CONSTRAINT IF EXISTS enrollment_tokens_kind,
  ADD CONSTRAINT enrollment_tokens_kind CHECK (kind = 'ci');

ALTER TABLE runners
  DROP CONSTRAINT IF EXISTS runners_kind,
  ADD CONSTRAINT runners_kind CHECK (kind = 'ci');

ALTER TABLE auto_tags
  DROP COLUMN IF EXISTS work_item_id;
