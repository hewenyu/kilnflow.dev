-- 审计加固（F-30、F-64、F-66、F-68、F-71）：
-- 补齐查询与保留期清理索引、移除 attempts 死列、补全 cloud_instance_id 外键与核心状态 CHECK 约束。

-- F-30：/runs 状态筛选与全仓库 workflow 去重查询索引。
CREATE INDEX runs_state_id ON runs (state, id DESC);
CREATE INDEX runs_workflow ON runs (workflow);

-- F-64：retention 定期清理所需索引（events_processed 已由 0009 创建）。
CREATE INDEX outbox_terminal_updated ON outbox (state, updated_at) WHERE state IN ('done', 'dead');
CREATE INDEX enrollment_tokens_expires ON enrollment_tokens (expires_at);
CREATE INDEX action_cache_expiry ON action_cache (coalesce(last_hit_at, created_at));
CREATE INDEX blobs_last_ref ON blobs (last_ref_at, digest);

-- F-66：清理已无生产读取方的死列。
ALTER TABLE attempts
  DROP COLUMN IF EXISTS log_size,
  DROP COLUMN IF EXISTS current_step;

-- F-68：清理历史悬挂引用后，为 cloud_instance_id 补齐 ON DELETE SET NULL 外键。
UPDATE enrollment_tokens
SET cloud_instance_id = NULL
WHERE cloud_instance_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM cloud_instances ci WHERE ci.id = enrollment_tokens.cloud_instance_id);

UPDATE ci_runners
SET cloud_instance_id = NULL
WHERE cloud_instance_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM cloud_instances ci WHERE ci.id = ci_runners.cloud_instance_id);

ALTER TABLE enrollment_tokens
  ADD CONSTRAINT enrollment_tokens_cloud_instance_id_fkey
    FOREIGN KEY (cloud_instance_id) REFERENCES cloud_instances(id) ON DELETE SET NULL;

ALTER TABLE ci_runners
  ADD CONSTRAINT ci_runners_cloud_instance_id_fkey
    FOREIGN KEY (cloud_instance_id) REFERENCES cloud_instances(id) ON DELETE SET NULL;

-- F-71：为核心状态列补齐 CHECK 约束，取值与 internal/server/store/states.go 保持一致。
ALTER TABLE runs
  ADD CONSTRAINT runs_state_check
    CHECK (state IN ('queued', 'active', 'succeeded', 'failed', 'cancelled', 'skipped'));

ALTER TABLE jobs
  ADD CONSTRAINT jobs_state_check
    CHECK (state IN ('waiting', 'pending', 'running', 'succeeded', 'failed', 'timed_out', 'cancelled', 'skipped'));

ALTER TABLE attempts
  ADD CONSTRAINT attempts_outcome_check
    CHECK (outcome IS NULL OR outcome IN ('succeeded', 'failed', 'infra_error', 'cancelled', 'timed_out'));
