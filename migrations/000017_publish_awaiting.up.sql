-- Platforms that finish a publication later. Additive only: existing rows get '' and NULL, no value is read or converted.
-- encrypted_publish_handle: what identifies the open publication at the platform, sealed for this post; '' = none.
-- awaiting_since: when the post entered AWAITING_PLATFORM. next_poll_at: when to ask next, also the claim of one poller.
-- A busy table makes this migration fail unchanged after 5 s instead of blocking publishing.
SET LOCAL lock_timeout = '5s';
ALTER TABLE posts
    ADD COLUMN IF NOT EXISTS encrypted_publish_handle TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS awaiting_since TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS next_poll_at TIMESTAMPTZ NULL;
