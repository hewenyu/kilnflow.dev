CREATE TABLE ai_cloud_oauth_clients (
  client_id     text        PRIMARY KEY,
  client_name   text        NOT NULL DEFAULT '',
  redirect_uris text[]      NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ai_cloud_oauth_grants (
  id                 bigserial   PRIMARY KEY,
  client_id          text        NOT NULL REFERENCES ai_cloud_oauth_clients(client_id) ON DELETE CASCADE,
  code_hash          bytea       UNIQUE,
  redirect_uri       text        NOT NULL DEFAULT '',
  code_challenge     text        NOT NULL DEFAULT '',
  code_expires_at    timestamptz,
  code_used_at       timestamptz,
  access_token_hash  bytea       UNIQUE,
  refresh_token_hash bytea       UNIQUE,
  resource           text        NOT NULL DEFAULT '',
  scope              text        NOT NULL DEFAULT '',
  access_expires_at  timestamptz,
  refresh_expires_at timestamptz,
  revoked_at         timestamptz,
  last_used_at       timestamptz,
  created_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ai_cloud_subscriptions (
  id                text        PRIMARY KEY,
  event_name        text        NOT NULL CHECK (event_name IN ('review.ready', 'review.cancelled')),
  repo_filter       text        NOT NULL DEFAULT '',
  arguments         jsonb       NOT NULL DEFAULT '{}',
  callback_url      text        NOT NULL,
  secret_ciphertext bytea       NOT NULL,
  secret_wrapped_dek bytea      NOT NULL,
  state             text        NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'unsubscribed', 'revoked')),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_cloud_subscriptions_active ON ai_cloud_subscriptions (event_name) WHERE state = 'active';

CREATE TABLE ai_review_runs (
  id                   bigserial   PRIMARY KEY,
  repo_id              bigint      NOT NULL REFERENCES repos(id),
  repo_name            text        NOT NULL,
  provider             text        NOT NULL DEFAULT 'codex-cloud',
  model                text        NOT NULL DEFAULT '',
  trigger_source       text        NOT NULL DEFAULT '',
  sender               text        NOT NULL DEFAULT '',
  pr_number            int         NOT NULL DEFAULT 0,
  head_ref             text        NOT NULL DEFAULT '',
  head_sha             text        NOT NULL,
  base_ref             text        NOT NULL DEFAULT '',
  base_sha             text        NOT NULL DEFAULT '',
  dedupe_key           text        UNIQUE,
  family_id            bigint      REFERENCES ai_review_runs(id),
  delivery_id          text,
  group_key            text        NOT NULL DEFAULT '',
  rerun_of             bigint      REFERENCES ai_review_runs(id),
  trigger_mode         text        NOT NULL DEFAULT 'parallel' CHECK (trigger_mode IN ('after_fast_ci', 'after_full_ci', 'parallel')),
  fast_checks          text[]      NOT NULL DEFAULT '{}',
  debounce_seconds     int         NOT NULL DEFAULT 0,
  debounce_until       timestamptz,
  max_concurrency      int         NOT NULL DEFAULT 1,
  bind_timeout_seconds int         NOT NULL DEFAULT 300,
  timeout_seconds      int         NOT NULL DEFAULT 3600,
  lost_retries         int         NOT NULL DEFAULT 2,
  rules_commit         text        NOT NULL DEFAULT '',
  rules_digest         text        NOT NULL DEFAULT '',
  instructions         text        NOT NULL DEFAULT '',
  allowed_repos        text[]      NOT NULL DEFAULT '{}',
  config_error         text        NOT NULL DEFAULT '',
  warnings             text        NOT NULL DEFAULT '',
  state                text        NOT NULL CHECK (state IN ('debouncing', 'waiting_ci', 'ready', 'running', 'succeeded', 'failed', 'cancelled', 'skipped')),
  state_reason         text        NOT NULL DEFAULT '',
  epoch                bigint      NOT NULL DEFAULT 0,
  attempt_count        int         NOT NULL DEFAULT 0,
  lost_count           int         NOT NULL DEFAULT 0,
  current_attempt_id   bigint,
  check_run_id         bigint,
  verdict              text        NOT NULL DEFAULT '',
  report               jsonb,
  summary_markdown     text        NOT NULL DEFAULT '',
  review_url           text        NOT NULL DEFAULT '',
  created_at           timestamptz NOT NULL DEFAULT now(),
  ready_at             timestamptz,
  started_at           timestamptz,
  finished_at          timestamptz,
  purged_at            timestamptz,
  updated_at           timestamptz NOT NULL DEFAULT now(),
  UNIQUE (family_id, delivery_id)
);
CREATE INDEX ai_review_runs_repo ON ai_review_runs (repo_id, id DESC);
CREATE INDEX ai_review_runs_pr ON ai_review_runs (repo_id, pr_number, head_sha, id DESC) WHERE pr_number > 0;
CREATE INDEX ai_review_runs_ready ON ai_review_runs (ready_at, id) WHERE state = 'ready';
CREATE INDEX ai_review_runs_open ON ai_review_runs (updated_at, id) WHERE state IN ('debouncing', 'waiting_ci', 'running');
CREATE INDEX ai_review_runs_open_group ON ai_review_runs (repo_id, group_key) WHERE state IN ('debouncing', 'waiting_ci', 'ready', 'running');
CREATE INDEX ai_review_runs_unpurged ON ai_review_runs (finished_at) WHERE finished_at IS NOT NULL AND purged_at IS NULL;

CREATE TABLE ai_review_attempts (
  id                 bigserial   PRIMARY KEY,
  run_id             bigint      NOT NULL REFERENCES ai_review_runs(id) ON DELETE CASCADE,
  number             int         NOT NULL,
  epoch              bigint      NOT NULL,
  idempotency_key    text        NOT NULL DEFAULT '',
  environment_id     text        NOT NULL DEFAULT '',
  session_id         text        NOT NULL DEFAULT '',
  session_url        text        NOT NULL DEFAULT '',
  task_brief         text        NOT NULL DEFAULT '',
  phase              text        NOT NULL CHECK (phase IN ('starting', 'running', 'succeeded', 'failed', 'timed_out', 'cancelled')),
  bind_deadline      timestamptz NOT NULL,
  bound_at           timestamptz,
  execution_deadline timestamptz NOT NULL,
  outcome_reason     text        NOT NULL DEFAULT '',
  verdict            text        NOT NULL DEFAULT '',
  report             jsonb,
  raw_output         text        NOT NULL DEFAULT '',
  started_at         timestamptz NOT NULL DEFAULT now(),
  finished_at        timestamptz,
  UNIQUE (run_id, epoch)
);
CREATE INDEX ai_review_attempts_run ON ai_review_attempts (run_id, id DESC);
CREATE INDEX ai_review_attempts_idem ON ai_review_attempts (idempotency_key) WHERE idempotency_key <> '';

ALTER TABLE ai_review_runs
  ADD CONSTRAINT ai_review_runs_current_attempt_fkey
  FOREIGN KEY (current_attempt_id) REFERENCES ai_review_attempts(id);
