-- 托管执行的 Provider 契约（docs/spec/11-ci-managed.md）：托管池的配置，以及托管 attempt 提交到外部平台之后的记录。
-- attempts.managed_pool 不加外键：删除池之后历史 attempt 仍显示它当时的 key。
CREATE SEQUENCE ci_managed_pools_version_seq;

CREATE TABLE ci_managed_pools (
  key             text PRIMARY KEY CHECK (key ~ '^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$'),
  version         bigint NOT NULL DEFAULT nextval('ci_managed_pools_version_seq'),
  provider        text NOT NULL,
  enabled         boolean NOT NULL DEFAULT true,
  platforms       text[] NOT NULL CHECK (cardinality(platforms) > 0),
  capabilities    text[] NOT NULL DEFAULT '{}',
  -- 一个执行槽的规格（平台上的机型）
  cpu             double precision NOT NULL CHECK (cpu > 0),
  memory_bytes    bigint NOT NULL CHECK (memory_bytes > 0),
  max_concurrent  int NOT NULL CHECK (max_concurrent > 0),
  -- 每个自然月（UTC）可用的执行分钟数；0 表示不限
  monthly_minutes int NOT NULL DEFAULT 0 CHECK (monthly_minutes >= 0),
  -- Provider 自己的配置（项目、区域、镜像等），由 Provider 校验
  config          jsonb NOT NULL,
  -- 平台凭据（信封加密，AAD 绑定池的 key）
  ciphertext      bytea NOT NULL,
  wrapped_dek     bytea NOT NULL,
  -- 平台拒绝提交之后暂停派发到这个时间；last_error 是最近一次被拒绝的原因
  paused_until    timestamptz,
  last_error      text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE attempts
  -- attempt token 的 SHA-256：一次性 Runner 用它调这次 attempt 的执行接口；清空即作废
  ADD COLUMN token_hash bytea,
  -- 平台上这次执行的标识和页面
  ADD COLUMN external_id text,
  ADD COLUMN external_url text,
  -- 写下提交意图的时间；这次提交独有的平台标记；一次性 Runner 开始执行的时间（按它计每月用量）
  ADD COLUMN submitted_at timestamptz,
  ADD COLUMN submit_tag text,
  ADD COLUMN exec_started_at timestamptz,
  ADD CONSTRAINT attempts_managed_only CHECK (managed_pool IS NOT NULL
    OR (token_hash IS NULL AND external_id IS NULL AND external_url IS NULL AND submitted_at IS NULL AND submit_tag IS NULL AND exec_started_at IS NULL));

-- 对账只看在途的托管 attempt
CREATE INDEX attempts_managed_open ON attempts (managed_pool) WHERE managed_pool IS NOT NULL AND outcome IS NULL;
-- 每月用量
CREATE INDEX attempts_managed_usage ON attempts (managed_pool, finished_at) WHERE exec_started_at IS NOT NULL;

-- 标记该 job 的终态（skipped/failed）是由规划期直接决定，沿用上一次结果时一并继承，供重跑预检使用而无需按文案反推。
ALTER TABLE jobs ADD COLUMN plan_terminal boolean NOT NULL DEFAULT false;
