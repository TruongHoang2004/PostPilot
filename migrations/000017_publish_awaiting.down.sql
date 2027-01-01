-- Without the handles nobody can ask the platforms any more, so every open publication ends first: FAILED, no retry,
-- may be public. Stop the workers and the API and empty both Redis queues first (docs/OPERATIONS_RUNBOOK.md).
SET LOCAL lock_timeout = '5s';
DO $$ BEGIN
-- Repeating it is safe: the migrator records the rollback in a second step.
IF EXISTS (SELECT FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'posts' AND column_name = 'encrypted_publish_handle') THEN
UPDATE posts
SET status = 'FAILED', next_retry_at = NULL, outcome_unknown = TRUE, publish_run = gen_random_uuid()::text,
    last_error_code = 0, last_error_message = 'outcome unknown: the platform can no longer be asked', updated_at = NOW()
WHERE status = 'AWAITING_PLATFORM'
   OR (encrypted_publish_handle <> '' AND status NOT IN ('PUBLISHED', 'CANCELLED'));
END IF; END $$;
ALTER TABLE posts
    DROP COLUMN IF EXISTS next_poll_at,
    DROP COLUMN IF EXISTS awaiting_since,
    DROP COLUMN IF EXISTS encrypted_publish_handle;
