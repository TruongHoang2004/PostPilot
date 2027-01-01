-- The options of every post are lost: only with the previous image running (docs/OPERATIONS_RUNBOOK.md).
SET LOCAL lock_timeout = '5s';
ALTER TABLE posts DROP COLUMN IF EXISTS platform_options;
