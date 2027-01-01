-- 云账号级空闲缓存盘数量预算（NULL 跟随 max_instances，0 表示不保留空闲缓存盘，N > 0 为显式上限）。

ALTER TABLE cloud_providers
  ADD COLUMN max_idle_cache_disks int CHECK (max_idle_cache_disks IS NULL OR max_idle_cache_disks >= 0);
