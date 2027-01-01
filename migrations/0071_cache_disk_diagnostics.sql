-- 隔离缓存盘与建机故障诊断列：记录缓存盘淘汰/删除原因与实例跨区回退轨迹，并幂等清理历史误污染错误。

ALTER TABLE cloud_cache_disks
  ADD COLUMN deletion_reason text NOT NULL DEFAULT '';

ALTER TABLE cloud_instances
  ADD COLUMN zone_fallback_note text NOT NULL DEFAULT '';

UPDATE cloud_cache_disks
SET last_error = ''
WHERE state = 'idle'
  AND boot_failures = 0
  AND (cooldown_until IS NULL OR cooldown_until <= now())
  AND last_error <> ''
  AND last_error ~* '(stockout|resource_pool_exhausted|quota|创建实例|配额|缺货|insufficient)';

UPDATE cloud_cache_disks
SET deletion_reason = CASE
      WHEN last_error = '管理员手动删除' THEN 'manual_delete'
      WHEN last_error LIKE '%超出缓存盘池数量上限%' THEN 'pool_cap'
      WHEN last_error LIKE '%闲置%' OR last_error LIKE '%过期%' THEN 'idle_expired'
      WHEN last_error LIKE '%配置不匹配%' OR last_error LIKE '%配置已变更%' THEN 'config_mismatch'
      WHEN last_error LIKE '%毒盘熔断%' THEN 'toxic_boot_failures'
      ELSE deletion_reason
    END,
    last_error = CASE
      WHEN last_error = '管理员手动删除'
        OR last_error LIKE '%超出缓存盘池数量上限%'
        OR last_error LIKE '%闲置%'
        OR last_error LIKE '%过期%'
        OR last_error LIKE '%配置不匹配%'
        OR last_error LIKE '%配置已变更%' THEN ''
      ELSE last_error
    END
WHERE state IN ('deleting', 'deleted')
  AND deletion_reason = ''
  AND last_error <> '';

UPDATE cloud_cache_disks
SET deletion_reason = 'create_failed'
WHERE state = 'failed'
  AND provider_ref = ''
  AND deletion_reason = '';
