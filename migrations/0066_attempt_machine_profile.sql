-- 记录每次 attempt 的执行机规格（机型标识与 CPU 核数），避免 C10 12h 清理后历史耗时估算与离线回放丢失机型维度。

ALTER TABLE attempts
  ADD COLUMN runner_cpu   double precision CHECK (runner_cpu IS NULL OR runner_cpu >= 0),
  ADD COLUMN machine_type text;
