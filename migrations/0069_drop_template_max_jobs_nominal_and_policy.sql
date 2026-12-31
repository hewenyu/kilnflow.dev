-- 移除模板多任务并发上限、标称匹配开关与三档扩容策略（C24：全链路单机单任务 + 直给并行扩容）。
ALTER TABLE cloud_templates
    DROP CONSTRAINT IF EXISTS cloud_templates_nominal_capacity_exclusive_chk,
    DROP COLUMN IF EXISTS nominal_capacity,
    DROP COLUMN IF EXISTS max_jobs;

DELETE FROM kv WHERE key = 'autoscaling.policy';
