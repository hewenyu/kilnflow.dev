-- 弹性算力拆项计费模型、缓存盘存盘费结算守卫与 attempt 执行画像持久化。

ALTER TABLE cloud_templates
  ADD COLUMN os_license_per_vcpu_hourly_usd double precision NOT NULL DEFAULT 0 CHECK (os_license_per_vcpu_hourly_usd >= 0),
  ADD COLUMN disk_gb_monthly_usd            double precision NOT NULL DEFAULT 0 CHECK (disk_gb_monthly_usd >= 0),
  ADD COLUMN ephemeral_ip_hourly_usd        double precision NOT NULL DEFAULT 0 CHECK (ephemeral_ip_hourly_usd >= 0),
  ADD COLUMN min_billing_seconds            int              NOT NULL DEFAULT 60 CHECK (min_billing_seconds >= 0);

ALTER TABLE cloud_instances
  ADD COLUMN cpu                            double precision NOT NULL DEFAULT 0 CHECK (cpu >= 0),
  ADD COLUMN boot_disk_size_gb              int              NOT NULL DEFAULT 0 CHECK (boot_disk_size_gb >= 0),
  ADD COLUMN os_license_per_vcpu_hourly_usd double precision NOT NULL DEFAULT 0 CHECK (os_license_per_vcpu_hourly_usd >= 0),
  ADD COLUMN disk_gb_monthly_usd            double precision NOT NULL DEFAULT 0 CHECK (disk_gb_monthly_usd >= 0),
  ADD COLUMN ephemeral_ip_hourly_usd        double precision NOT NULL DEFAULT 0 CHECK (ephemeral_ip_hourly_usd >= 0),
  ADD COLUMN min_billing_seconds            int              NOT NULL DEFAULT 60 CHECK (min_billing_seconds >= 0);

ALTER TABLE cloud_cache_disks
  ADD COLUMN disk_gb_monthly_usd double precision NOT NULL DEFAULT 0 CHECK (disk_gb_monthly_usd >= 0),
  ADD COLUMN billed_reported     boolean          NOT NULL DEFAULT false;

ALTER TABLE cloud_usage_monthly
  ADD COLUMN exec_seconds     bigint           NOT NULL DEFAULT 0,
  ADD COLUMN compute_cost_usd double precision NOT NULL DEFAULT 0,
  ADD COLUMN license_cost_usd double precision NOT NULL DEFAULT 0,
  ADD COLUMN disk_cost_usd    double precision NOT NULL DEFAULT 0,
  ADD COLUMN ip_cost_usd      double precision NOT NULL DEFAULT 0;

ALTER TABLE attempts
  ADD COLUMN prepare_ms        bigint,
  ADD COLUMN step_ms           bigint,
  ADD COLUMN upload_ms         bigint,
  ADD COLUMN peak_memory_bytes bigint,
  ADD COLUMN oom_killed        boolean NOT NULL DEFAULT false,
  ADD COLUMN cache_hits        jsonb;
