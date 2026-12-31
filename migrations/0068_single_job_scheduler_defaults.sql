-- 单机单任务调度默认值清理：新仓库并发默认不限（0），存量默认 8 归 0；弹性模板排队宽限默认 0 秒。
ALTER TABLE repos ALTER COLUMN max_concurrency SET DEFAULT 0;
UPDATE repos SET max_concurrency = 0 WHERE max_concurrency = 8;
ALTER TABLE cloud_templates ALTER COLUMN queue_grace_seconds SET DEFAULT 0;
