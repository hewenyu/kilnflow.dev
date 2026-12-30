-- 弹性缓存盘跨套餐共享池、仓库亲和与可用区健康度统计。

ALTER TABLE cloud_cache_disks
  ADD COLUMN arch_key     text   NOT NULL DEFAULT '',
  ADD COLUMN last_repo_id bigint;

UPDATE cloud_cache_disks d
SET arch_key = coalesce(t.platforms[1], '')
FROM cloud_templates t
WHERE t.id = d.template_id AND d.arch_key = '';

CREATE INDEX cloud_cache_disks_idle_pool_lookup
  ON cloud_cache_disks (provider_id, arch_key, disk_type, size_gb, last_used_at DESC)
  WHERE state = 'idle';

CREATE TABLE cloud_zone_health (
  provider_id      bigint      NOT NULL REFERENCES cloud_providers(id) ON DELETE CASCADE,
  template_id      bigint      NOT NULL REFERENCES cloud_templates(id) ON DELETE CASCADE,
  zone             text        NOT NULL,
  stockout_count   int         NOT NULL DEFAULT 0 CHECK (stockout_count >= 0),
  preempt_count    int         NOT NULL DEFAULT 0 CHECK (preempt_count >= 0),
  success_count    int         NOT NULL DEFAULT 0 CHECK (success_count >= 0),
  last_stockout_at timestamptz,
  last_preempt_at  timestamptz,
  updated_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (provider_id, template_id, zone)
);
