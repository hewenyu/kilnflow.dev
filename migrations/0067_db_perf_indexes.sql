-- 数据库性能索引与滚动统计列（DB-01..08、DB-11、DB-13..16）。

-- Runs / Jobs / Retention / Nonces / Outbox / Audit
CREATE INDEX runs_repo_workflow_id
  ON runs (repo_id, workflow, id DESC);

CREATE INDEX runs_live_artifacts
  ON runs (id)
  WHERE purged_at IS NULL OR finished_at IS NULL OR purged_at <= finished_at;

CREATE INDEX jobs_orphan_manifest
  ON jobs (id)
  WHERE run_id IS NULL AND result_manifest IS NOT NULL;

CREATE INDEX jobs_normal_queued_at
  ON jobs (coalesce(queued_at, created_at))
  WHERE kind = 'normal';

DROP INDEX IF EXISTS jobs_run;

CREATE INDEX audit_log_actor_id
  ON audit_log (lower(actor), id DESC);

CREATE INDEX audit_log_actor_distinct
  ON audit_log (actor)
  WHERE NOT starts_with(lower(actor), 'runner:');

CREATE INDEX audit_log_login
  ON audit_log (lower(actor), created_at DESC)
  WHERE action = 'login';

CREATE INDEX auth_nonces_created_at
  ON auth_nonces (created_at);

CREATE INDEX outbox_active_id
  ON outbox (state, id DESC)
  WHERE state IN ('pending', 'dead');

-- Merge Queue / Auto Tags / PR Plans
CREATE INDEX merge_queue_repo_pr
  ON merge_queue (repo_id, pr_number, id DESC);

CREATE INDEX auto_tags_repo_pr
  ON auto_tags (repo_id, pr_number, id DESC);

CREATE INDEX auto_tags_visible
  ON auto_tags (repo_id, id DESC)
  WHERE NOT (state = 'skipped' AND skip_code = 'branch_not_release');

CREATE INDEX pr_plans_planned_at
  ON pr_plans (planned_at);

-- FK 补齐与 Autoscale 查询/清理索引
CREATE INDEX cloud_instances_runner_id
  ON cloud_instances (runner_id)
  WHERE runner_id IS NOT NULL;

CREATE INDEX ci_runners_cloud_instance_id
  ON ci_runners (cloud_instance_id)
  WHERE cloud_instance_id IS NOT NULL;

CREATE INDEX enrollment_tokens_cloud_instance_id
  ON enrollment_tokens (cloud_instance_id)
  WHERE cloud_instance_id IS NOT NULL;

CREATE INDEX enrollment_tokens_runner_id
  ON enrollment_tokens (runner_id)
  WHERE runner_id IS NOT NULL;

CREATE INDEX runner_cache_purges_runner
  ON runner_cache_purges (runner_id, id DESC);

CREATE INDEX cloud_instances_unbilled
  ON cloud_instances (id)
  WHERE state IN ('terminated', 'failed') AND NOT billed_reported;

CREATE INDEX cloud_instances_purge
  ON cloud_instances (terminated_at)
  WHERE state IN ('terminated', 'failed') AND billed_reported;

CREATE INDEX cloud_instances_created
  ON cloud_instances (created_at DESC, id DESC);

CREATE INDEX cloud_instances_tpl_booted
  ON cloud_instances (template_id, booted_at DESC, id DESC)
  WHERE booted_at IS NOT NULL;

CREATE INDEX cloud_cache_disks_unbilled
  ON cloud_cache_disks (id)
  WHERE state IN ('deleted', 'failed') AND NOT billed_reported;

CREATE INDEX cloud_cache_disks_purge
  ON cloud_cache_disks (deleted_at)
  WHERE state IN ('deleted', 'failed') AND billed_reported;

ALTER TABLE cloud_zone_health
  ADD COLUMN last_success_at timestamptz;
