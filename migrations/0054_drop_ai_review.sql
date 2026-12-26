DELETE FROM outbox
WHERE kind IN ('ai.check_run', 'ai.pr_review', 'ai.mcp_webhook')
  AND state <> 'done';

ALTER TABLE IF EXISTS ai_review_runs DROP CONSTRAINT IF EXISTS ai_review_runs_current_attempt_fkey;

DROP TABLE IF EXISTS ai_review_attempts;
DROP TABLE IF EXISTS ai_review_runs;
DROP TABLE IF EXISTS ai_cloud_subscriptions;
DROP TABLE IF EXISTS ai_cloud_oauth_grants;
DROP TABLE IF EXISTS ai_cloud_oauth_clients;

ALTER TABLE merge_queue DROP COLUMN IF EXISTS conflict_base;
