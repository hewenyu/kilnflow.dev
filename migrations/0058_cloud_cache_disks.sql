-- 弹性云 Runner 持久化缓存数据盘：模板配置列与缓存盘生命周期持久化。

ALTER TABLE cloud_templates
  ADD COLUMN cache_disk_enabled boolean NOT NULL DEFAULT false,
  ADD COLUMN cache_disk_size_gb int NOT NULL DEFAULT 0 CHECK (cache_disk_size_gb >= 0),
  ADD CONSTRAINT cloud_templates_cache_disk_size_check
    CHECK (NOT cache_disk_enabled OR cache_disk_size_gb > 0);

CREATE TABLE cloud_cache_disks (
  id                   bigserial   PRIMARY KEY,
  provider_id          bigint      NOT NULL REFERENCES cloud_providers(id) ON DELETE CASCADE,
  template_id          bigint      NOT NULL REFERENCES cloud_templates(id) ON DELETE CASCADE,
  name                 text        NOT NULL UNIQUE,
  zone                 text        NOT NULL DEFAULT '',
  provider_ref         text        NOT NULL DEFAULT '',
  size_gb              int         NOT NULL CHECK (size_gb > 0),
  disk_type            text        NOT NULL DEFAULT '',
  state                text        NOT NULL CHECK (state IN ('creating', 'attached', 'idle', 'deleting', 'deleted', 'failed')),
  attached_instance_id bigint      REFERENCES cloud_instances(id) ON DELETE RESTRICT,
  boot_failures        int         NOT NULL DEFAULT 0 CHECK (boot_failures >= 0),
  cooldown_until       timestamptz,
  last_used_at         timestamptz NOT NULL DEFAULT now(),
  created_at           timestamptz NOT NULL DEFAULT now(),
  deleted_at           timestamptz,
  last_error           text        NOT NULL DEFAULT '',
  CONSTRAINT cloud_cache_disks_attached_state_check
    CHECK ((state IN ('creating', 'attached')) = (attached_instance_id IS NOT NULL)),
  CONSTRAINT cloud_cache_disks_cloud_ref_check
    CHECK (state NOT IN ('attached', 'idle') OR (zone <> '' AND provider_ref <> '')),
  CONSTRAINT cloud_cache_disks_deleted_at_check
    CHECK (state NOT IN ('deleted', 'failed') OR deleted_at IS NOT NULL)
);

CREATE UNIQUE INDEX cloud_cache_disks_attached_instance_uniq
  ON cloud_cache_disks (attached_instance_id)
  WHERE attached_instance_id IS NOT NULL;

CREATE INDEX cloud_cache_disks_idle_lookup
  ON cloud_cache_disks (template_id, last_used_at DESC)
  WHERE state = 'idle';

CREATE INDEX cloud_cache_disks_active
  ON cloud_cache_disks (provider_id, template_id, state)
  WHERE state IN ('creating', 'attached', 'idle', 'deleting');
