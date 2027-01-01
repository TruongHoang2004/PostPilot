-- Publishing runs. Additive only: existing rows get '' and FALSE, no value is read or converted.
-- publish_run says which attempt a post is in: only its holder may start the post or write its outcome.
-- outcome_unknown: an earlier run sent something and nobody knows whether the post is public.
-- A busy table makes this migration fail unchanged after 5 s instead of blocking publishing.
SET LOCAL lock_timeout = '5s';
ALTER TABLE posts
    ADD COLUMN IF NOT EXISTS publish_run TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS outcome_unknown BOOLEAN NOT NULL DEFAULT FALSE;
-- Recovery and polling look at the few posts in flight once a minute or more often.
CREATE INDEX IF NOT EXISTS idx_posts_in_flight
    ON posts(organization_id, status)
    WHERE status IN ('QUEUED', 'PROCESSING', 'AWAITING_PLATFORM');
