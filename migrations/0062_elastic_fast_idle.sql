-- 模板级队列/下游 DAG 感知主动快速空闲回收阈值（秒，0 表示关闭）。
ALTER TABLE cloud_templates
  ADD COLUMN fast_idle_timeout_seconds int NOT NULL DEFAULT 60 CHECK (fast_idle_timeout_seconds >= 0);
