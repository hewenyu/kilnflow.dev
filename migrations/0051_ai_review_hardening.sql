ALTER TABLE ai_review_runs
  ADD COLUMN review_state text NOT NULL DEFAULT 'pending'
    CHECK (review_state IN ('pending', 'publishing', 'published', 'unknown'));

UPDATE ai_review_runs SET review_state = 'published' WHERE review_url <> '';

ALTER TABLE ai_cloud_oauth_grants
  ADD COLUMN prev_access_token_hash bytea,
  ADD COLUMN prev_access_expires_at timestamptz;

CREATE INDEX ai_cloud_oauth_grants_prev_access
  ON ai_cloud_oauth_grants (prev_access_token_hash)
  WHERE prev_access_token_hash IS NOT NULL;

DROP INDEX ai_review_attempts_idem;
CREATE UNIQUE INDEX ai_review_attempts_idem
  ON ai_review_attempts (run_id, idempotency_key)
  WHERE idempotency_key <> '';

DROP INDEX ai_review_runs_pr;
CREATE INDEX ai_review_runs_pr
  ON ai_review_runs (repo_id, pr_number, head_sha, base_ref, id DESC)
  WHERE pr_number > 0;

CREATE INDEX ai_review_runs_repo_sha ON ai_review_runs (repo_id, head_sha);
CREATE INDEX ai_review_runs_running_repo ON ai_review_runs (repo_id) WHERE state = 'running';

DROP INDEX ai_review_runs_open;
CREATE INDEX ai_review_runs_debouncing ON ai_review_runs (debounce_until, id) WHERE state = 'debouncing';
CREATE INDEX ai_review_runs_waiting_ci ON ai_review_runs (id) WHERE state = 'waiting_ci';
CREATE INDEX ai_review_runs_running ON ai_review_runs (id) WHERE state = 'running';
