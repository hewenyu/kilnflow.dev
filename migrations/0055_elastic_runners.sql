-- 多云弹性按需临时 Runner 与云账号/模板/实例/月度用量持久化。
ALTER TABLE enrollment_tokens
  ADD COLUMN ephemeral boolean NOT NULL DEFAULT false,
  ADD COLUMN spot boolean NOT NULL DEFAULT false,
  ADD COLUMN bound_name text NOT NULL DEFAULT '',
  ADD COLUMN cloud_instance_id bigint;

ALTER TABLE ci_runners
  ADD COLUMN ephemeral boolean NOT NULL DEFAULT false,
  ADD COLUMN spot boolean NOT NULL DEFAULT false,
  ADD COLUMN cloud_instance_id bigint,
  ADD COLUMN archived_at timestamptz;

CREATE TABLE cloud_providers (
  id               bigserial   PRIMARY KEY,
  name             text        NOT NULL UNIQUE,
  kind             text        NOT NULL CHECK (kind IN ('gcp')),
  enabled          boolean     NOT NULL DEFAULT true,
  max_instances    int         NOT NULL DEFAULT 5 CHECK (max_instances >= 0),
  config           jsonb       NOT NULL DEFAULT '{}',
  credentials_ct   bytea,
  credentials_dek  bytea,
  credentials_hint text        NOT NULL DEFAULT '',
  last_error       text        NOT NULL DEFAULT '',
  last_checked_at  timestamptz,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE cloud_templates (
  id                         bigserial        PRIMARY KEY,
  provider_id                bigint           NOT NULL REFERENCES cloud_providers(id) ON DELETE CASCADE,
  name                       text             NOT NULL UNIQUE,
  pool                       text             NOT NULL DEFAULT 'default',
  scale_mode                 text             NOT NULL DEFAULT 'auto' CHECK (scale_mode IN ('off', 'missing_only', 'auto')),
  platforms                  text[]           NOT NULL DEFAULT '{}',
  executors                  text[]           NOT NULL DEFAULT '{}',
  cpu                        double precision NOT NULL CHECK (cpu > 0),
  memory_bytes               bigint           NOT NULL CHECK (memory_bytes > 0),
  max_jobs                   int              NOT NULL DEFAULT 1 CHECK (max_jobs > 0),
  spot                       boolean          NOT NULL DEFAULT true,
  hourly_cost_usd            double precision NOT NULL DEFAULT 0 CHECK (hourly_cost_usd >= 0),
  priority                   int              NOT NULL DEFAULT 100,
  max_instances              int              NOT NULL DEFAULT 2 CHECK (max_instances >= 0),
  queue_grace_seconds        int              NOT NULL DEFAULT 60 CHECK (queue_grace_seconds >= 0),
  idle_timeout_seconds       int              NOT NULL DEFAULT 600 CHECK (idle_timeout_seconds >= 60),
  first_idle_timeout_seconds int              NOT NULL DEFAULT 300 CHECK (first_idle_timeout_seconds >= 60),
  max_lifetime_seconds       int              NOT NULL DEFAULT 21600 CHECK (max_lifetime_seconds >= 300),
  provider_config            jsonb            NOT NULL DEFAULT '{}',
  cooldown_until             timestamptz,
  last_error                 text             NOT NULL DEFAULT '',
  created_at                 timestamptz      NOT NULL DEFAULT now(),
  updated_at                 timestamptz      NOT NULL DEFAULT now()
);

CREATE TABLE cloud_instances (
  id                 bigserial        PRIMARY KEY,
  provider_id        bigint           NOT NULL REFERENCES cloud_providers(id) ON DELETE CASCADE,
  template_id        bigint           NOT NULL REFERENCES cloud_templates(id) ON DELETE CASCADE,
  name               text             NOT NULL UNIQUE,
  zone               text             NOT NULL DEFAULT '',
  provider_ref       text             NOT NULL DEFAULT '',
  request_id         text             NOT NULL DEFAULT '',
  runner_id          bigint           REFERENCES runners(id) ON DELETE SET NULL,
  state              text             NOT NULL CHECK (state IN ('creating', 'booting', 'online', 'draining', 'deleting', 'terminated', 'failed')),
  spot               boolean          NOT NULL DEFAULT true,
  hourly_cost_usd    double precision NOT NULL DEFAULT 0,
  trigger_reason     text             NOT NULL DEFAULT '',
  termination_reason text             NOT NULL DEFAULT '',
  jobs_executed      int              NOT NULL DEFAULT 0,
  billed_reported    boolean          NOT NULL DEFAULT false,
  created_at         timestamptz      NOT NULL DEFAULT now(),
  booted_at          timestamptz,
  terminated_at      timestamptz,
  last_error         text             NOT NULL DEFAULT ''
);

CREATE INDEX cloud_instances_active
  ON cloud_instances (template_id, state)
  WHERE state IN ('creating', 'booting', 'online', 'draining', 'deleting');

CREATE TABLE cloud_usage_monthly (
  month              text             NOT NULL,
  provider_kind      text             NOT NULL,
  provider_name      text             NOT NULL,
  template_name      text             NOT NULL,
  spot               boolean          NOT NULL,
  launches           int              NOT NULL DEFAULT 0,
  failures           int              NOT NULL DEFAULT 0,
  preemptions        int              NOT NULL DEFAULT 0,
  jobs_executed      int              NOT NULL DEFAULT 0,
  runtime_seconds    bigint           NOT NULL DEFAULT 0,
  estimated_cost_usd double precision NOT NULL DEFAULT 0,
  updated_at         timestamptz      NOT NULL DEFAULT now(),
  PRIMARY KEY (month, provider_kind, provider_name, template_name, spot)
);
