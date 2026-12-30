-- 退役 C22 托管池预留：清理 attempts.managed_pool / phase 遗留列并恢复 Native runner 约束。
UPDATE jobs SET current_attempt_id = NULL
WHERE current_attempt_id IN (SELECT id FROM attempts WHERE managed_pool IS NOT NULL);
DELETE FROM attempts WHERE managed_pool IS NOT NULL;
ALTER TABLE attempts
  DROP CONSTRAINT IF EXISTS attempts_executor_known,
  DROP CONSTRAINT IF EXISTS attempts_native_running,
  DROP COLUMN IF EXISTS managed_pool,
  DROP COLUMN IF EXISTS phase,
  ADD CONSTRAINT attempts_runner_known CHECK (runner_id IS NOT NULL OR runner_name IS NOT NULL);
