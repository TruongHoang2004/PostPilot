-- Loses which posts may already be public: stop the workers and the API and empty both Redis queues first, and set
-- QUEUED posts to SCHEDULED afterwards (docs/OPERATIONS_RUNBOOK.md).
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_posts_in_flight;
ALTER TABLE posts
    DROP COLUMN IF EXISTS outcome_unknown,
    DROP COLUMN IF EXISTS publish_run;
