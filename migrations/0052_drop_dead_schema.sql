DROP TABLE IF EXISTS config_versions;

ALTER TABLE jobs
  DROP COLUMN IF EXISTS config_version,
  DROP COLUMN IF EXISTS parent_job_id,
  DROP COLUMN IF EXISTS key_parts;

ALTER TABLE environments
  DROP COLUMN IF EXISTS sync_github_deployments;

ALTER TABLE runs
  DROP COLUMN IF EXISTS workflow_blob_sha;

ALTER TABLE attempts
  DROP COLUMN IF EXISTS cpu_seconds;

ALTER TABLE action_cache
  DROP COLUMN IF EXISTS suspect;

ALTER TABLE auto_tags
  DROP COLUMN IF EXISTS head_ref;

ALTER TABLE auto_tag_candidates
  DROP COLUMN IF EXISTS head_ref;

ALTER TABLE events
  DROP COLUMN IF EXISTS installation_id,
  DROP COLUMN IF EXISTS source;

ALTER TABLE outbox
  DROP COLUMN IF EXISTS installation_id;

ALTER TABLE ai_review_runs
  DROP COLUMN IF EXISTS warnings;

ALTER TABLE ai_cloud_oauth_grants
  DROP COLUMN IF EXISTS last_used_at;
