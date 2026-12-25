-- Dot / Codex Cloud MCP 审计演练：独立于生产 ai_requests / ai_reviews / merge_queue，
-- 不产生正式 Check Run、PR Review 评论或合并门禁结果。

CREATE TABLE ai_mcp_principals (
  id             bigserial   PRIMARY KEY,
  subject        text        NOT NULL UNIQUE,
  name           text        NOT NULL,
  token_hash     bytea       NOT NULL UNIQUE,
  scopes         text[]      NOT NULL DEFAULT '{}',
  allowed_repos  text[]      NOT NULL DEFAULT '{}',
  environments   jsonb       NOT NULL DEFAULT '{}',
  state          text        NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'revoked')),
  created_at     timestamptz NOT NULL DEFAULT now(),
  revoked_at     timestamptz,
  last_used_at   timestamptz
);

CREATE TABLE ai_mcp_oauth_clients (
  client_id     text        PRIMARY KEY,
  client_name   text        NOT NULL DEFAULT '',
  redirect_uris text[]      NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ai_mcp_oauth_codes (
  code_hash      bytea       PRIMARY KEY,
  client_id      text        NOT NULL REFERENCES ai_mcp_oauth_clients(client_id) ON DELETE CASCADE,
  principal_id   bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  redirect_uri   text        NOT NULL,
  resource       text        NOT NULL,
  scope          text        NOT NULL,
  code_challenge text        NOT NULL,
  expires_at     timestamptz NOT NULL,
  used_at        timestamptz,
  created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ai_mcp_tokens (
  id                 bigserial   PRIMARY KEY,
  principal_id       bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  client_id          text        NOT NULL DEFAULT '',
  token_hash         bytea       NOT NULL UNIQUE,
  refresh_token_hash bytea       UNIQUE,
  resource           text        NOT NULL,
  scope              text        NOT NULL,
  expires_at         timestamptz NOT NULL,
  refresh_expires_at timestamptz,
  revoked_at         timestamptz,
  created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_mcp_tokens_principal ON ai_mcp_tokens (principal_id) WHERE revoked_at IS NULL;

CREATE TABLE ai_mcp_verified_callbacks (
  principal_id   bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  callback_url   text        NOT NULL,
  verified_until timestamptz NOT NULL,
  PRIMARY KEY (principal_id, callback_url)
);

CREATE TABLE ai_mcp_subscriptions (
  id                     text        PRIMARY KEY,
  principal_id           bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  event_name             text        NOT NULL CHECK (event_name IN ('review.ready', 'review.cancelled')),
  arguments              jsonb       NOT NULL DEFAULT '{}',
  repo_filter            text        NOT NULL DEFAULT '',
  callback_url           text        NOT NULL,
  secret_ciphertext      bytea       NOT NULL,
  secret_wrapped_dek     bytea       NOT NULL,
  prev_secret_ciphertext bytea,
  prev_secret_wrapped_dek bytea,
  prev_secret_until      timestamptz,
  refresh_before         timestamptz,
  state                  text        NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'unsubscribed', 'revoked', 'expired')),
  renewal_alerted_at     timestamptz,
  created_at             timestamptz NOT NULL DEFAULT now(),
  updated_at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_mcp_subscriptions_active ON ai_mcp_subscriptions (event_name, state) WHERE state = 'active';
CREATE INDEX ai_mcp_subscriptions_principal ON ai_mcp_subscriptions (principal_id) WHERE state = 'active';

CREATE TABLE ai_mcp_deliveries (
  id              bigserial   PRIMARY KEY,
  event_id        text        NOT NULL UNIQUE,
  subscription_id text        NOT NULL REFERENCES ai_mcp_subscriptions(id) ON DELETE CASCADE,
  event_name      text        NOT NULL CHECK (event_name IN ('review.ready', 'review.cancelled')),
  coalesce_key    text,
  occurred_at     timestamptz NOT NULL,
  payload         jsonb       NOT NULL,
  state           text        NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'dead')),
  attempts        int         NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  last_status     int         NOT NULL DEFAULT 0,
  last_error      text        NOT NULL DEFAULT '',
  delivered_at    timestamptz,
  updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX ai_mcp_deliveries_coalesce ON ai_mcp_deliveries (coalesce_key)
  WHERE state = 'pending' AND attempts = 0 AND coalesce_key IS NOT NULL;
CREATE INDEX ai_mcp_deliveries_due ON ai_mcp_deliveries (next_attempt_at, id) WHERE state = 'pending';

CREATE TABLE ai_cloud_tasks (
  id                   bigserial   PRIMARY KEY,
  repo_id              bigint      NOT NULL,
  repo_name            text        NOT NULL,
  mode                 text        NOT NULL CHECK (mode IN ('pr_diff', 'manual_snapshot', 'design', 'rereview')),
  trigger_source       text        NOT NULL DEFAULT '',
  pr_number            int         NOT NULL DEFAULT 0,
  head_ref             text        NOT NULL DEFAULT '',
  head_sha             text        NOT NULL,
  base_ref             text        NOT NULL DEFAULT '',
  base_sha             text        NOT NULL DEFAULT '',
  dedupe_key           text        NOT NULL UNIQUE,
  dedupe_gen           int         NOT NULL DEFAULT 1,
  group_key            text        NOT NULL DEFAULT '',
  rerun_of             bigint      REFERENCES ai_cloud_tasks(id),
  trigger_mode         text        NOT NULL CHECK (trigger_mode IN ('after_fast_ci', 'after_full_ci', 'parallel')),
  fast_checks          text[]      NOT NULL DEFAULT '{}',
  debounce_seconds     int         NOT NULL DEFAULT 45,
  debounce_until       timestamptz,
  max_concurrency      int         NOT NULL DEFAULT 1,
  bind_timeout_seconds int         NOT NULL DEFAULT 300,
  timeout_seconds      int         NOT NULL DEFAULT 3600,
  result_grace_seconds int         NOT NULL DEFAULT 600,
  lost_retries         int         NOT NULL DEFAULT 2,
  priority             int         NOT NULL DEFAULT 1,
  requested_policy     jsonb       NOT NULL,
  scope_ref            text        NOT NULL,
  policy_ref           text        NOT NULL,
  rules_commit         text        NOT NULL DEFAULT '',
  rules_digest         text        NOT NULL DEFAULT '',
  instructions         text        NOT NULL DEFAULT '',
  allowed_repos        text[]      NOT NULL DEFAULT '{}',
  prior_findings       jsonb       NOT NULL DEFAULT '[]',
  ci_snapshot          jsonb       NOT NULL DEFAULT '{}',
  dev_agents           text[]      NOT NULL DEFAULT '{}',
  state                text        NOT NULL CHECK (state IN ('debouncing', 'waiting_ci', 'ready', 'running', 'blocked', 'succeeded', 'failed', 'timed_out', 'cancelled')),
  state_reason         text        NOT NULL DEFAULT '',
  last_skip_reason     text        NOT NULL DEFAULT '',
  ready_gen            int         NOT NULL DEFAULT 0,
  ready_at             timestamptz,
  last_notified_at     timestamptz,
  epoch                bigint      NOT NULL DEFAULT 0,
  attempt_count        int         NOT NULL DEFAULT 0,
  lost_count           int         NOT NULL DEFAULT 0,
  current_attempt_id   bigint,
  cancel_requested     boolean     NOT NULL DEFAULT false,
  cancel_reason        text        NOT NULL DEFAULT '',
  created_at           timestamptz NOT NULL DEFAULT now(),
  updated_at           timestamptz NOT NULL DEFAULT now(),
  started_at           timestamptz,
  finished_at          timestamptz
);
CREATE INDEX ai_cloud_tasks_ready ON ai_cloud_tasks (priority DESC, ready_at, id) WHERE state = 'ready';
CREATE INDEX ai_cloud_tasks_waiting ON ai_cloud_tasks (updated_at, id) WHERE state IN ('debouncing', 'waiting_ci');
CREATE INDEX ai_cloud_tasks_running ON ai_cloud_tasks (repo_id, id) WHERE state = 'running';
CREATE INDEX ai_cloud_tasks_open_group ON ai_cloud_tasks (repo_id, group_key) WHERE state IN ('debouncing', 'waiting_ci', 'ready', 'running');

CREATE TABLE ai_cloud_attempts (
  id                   bigserial   PRIMARY KEY,
  task_id              bigint      NOT NULL REFERENCES ai_cloud_tasks(id) ON DELETE CASCADE,
  epoch                bigint      NOT NULL,
  ready_gen            int         NOT NULL,
  principal_id         bigint      NOT NULL REFERENCES ai_mcp_principals(id),
  idempotency_key      text        NOT NULL UNIQUE,
  correlation_id       text        NOT NULL UNIQUE,
  environment_id       text        NOT NULL,
  workdir              text        NOT NULL DEFAULT '',
  scope_ref            text        NOT NULL,
  policy_ref           text        NOT NULL,
  policy_snapshot      jsonb       NOT NULL,
  task_brief           text        NOT NULL,
  task_brief_digest    text        NOT NULL,
  phase                text        NOT NULL CHECK (phase IN ('starting', 'running', 'succeeded', 'failed', 'timed_out', 'cancelled')),
  launch_granted       boolean     NOT NULL DEFAULT true,
  session_id           text,
  session_url          text        NOT NULL DEFAULT '',
  bind_deadline        timestamptz NOT NULL,
  bound_at             timestamptz,
  execution_deadline   timestamptz,
  grace_deadline       timestamptz,
  progress             jsonb       NOT NULL DEFAULT '{}',
  final_key            text        UNIQUE,
  submission_digest    text,
  submission_mode      text        CHECK (submission_mode IN ('compact_json', 'upload_receipt', 'failure')),
  verdict              text        NOT NULL DEFAULT '',
  failure_stage        text        NOT NULL DEFAULT '',
  failure_code         text        NOT NULL DEFAULT '',
  failure_message      text        NOT NULL DEFAULT '',
  missing_conditions   text[]      NOT NULL DEFAULT '{}',
  reviewed_head_sha    text        NOT NULL DEFAULT '',
  reviewed_base_sha    text        NOT NULL DEFAULT '',
  raw_report           bytea,
  raw_report_sha256    text        NOT NULL DEFAULT '',
  parsed_report        jsonb,
  result_ack           jsonb,
  quota_leak_warned    boolean     NOT NULL DEFAULT false,
  archive_state        text        NOT NULL DEFAULT 'none' CHECK (archive_state IN ('none', 'confirmed', 'archived', 'failed')),
  archive_confirmed_at timestamptz,
  archived_at          timestamptz,
  archive_attempts     int         NOT NULL DEFAULT 0,
  archive_error        text        NOT NULL DEFAULT '',
  created_at           timestamptz NOT NULL DEFAULT now(),
  finished_at          timestamptz,
  UNIQUE (task_id, epoch)
);
CREATE UNIQUE INDEX ai_cloud_attempts_session ON ai_cloud_attempts (principal_id, session_id) WHERE session_id IS NOT NULL;
CREATE INDEX ai_cloud_attempts_starting ON ai_cloud_attempts (bind_deadline) WHERE phase = 'starting';
CREATE INDEX ai_cloud_attempts_running ON ai_cloud_attempts (grace_deadline) WHERE phase = 'running';

ALTER TABLE ai_cloud_tasks
  ADD CONSTRAINT ai_cloud_tasks_current_attempt_fkey
  FOREIGN KEY (current_attempt_id) REFERENCES ai_cloud_attempts(id);

CREATE TABLE ai_cloud_acquire_refs (
  principal_id    bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  acquire_ref     text        NOT NULL,
  attempt_id      bigint      REFERENCES ai_cloud_attempts(id) ON DELETE CASCADE,
  subscription_id text        REFERENCES ai_mcp_subscriptions(id) ON DELETE SET NULL,
  repo_filter     text        NOT NULL DEFAULT '',
  invalidated     boolean     NOT NULL DEFAULT false,
  created_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (principal_id, acquire_ref)
);

CREATE TABLE ai_cloud_uploads (
  slot_id      text        PRIMARY KEY,
  attempt_id   bigint      NOT NULL REFERENCES ai_cloud_attempts(id) ON DELETE CASCADE,
  epoch        bigint      NOT NULL,
  principal_id bigint      NOT NULL REFERENCES ai_mcp_principals(id) ON DELETE CASCADE,
  token_hash   bytea       NOT NULL,
  expires_at   timestamptz NOT NULL,
  max_bytes    int         NOT NULL,
  max_puts     int         NOT NULL DEFAULT 1,
  put_count    int         NOT NULL DEFAULT 0,
  receipt_id   text        UNIQUE,
  raw_report   bytea,
  raw_sha256   text        NOT NULL DEFAULT '',
  uploaded_at  timestamptz,
  consumed_at  timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_cloud_uploads_attempt ON ai_cloud_uploads (attempt_id, epoch);
