-- The options of every library item are lost: only with the previous image running (docs/OPERATIONS_RUNBOOK.md).
SET LOCAL lock_timeout = '5s';
ALTER TABLE library_items DROP COLUMN IF EXISTS platform_options;
