ALTER TABLE ai_cloud_subscriptions
  ADD COLUMN failure_count integer NOT NULL DEFAULT 0;

CREATE INDEX ai_review_attempts_idempotency_idx
  ON ai_review_attempts (idempotency_key)
  WHERE idempotency_key <> '';
