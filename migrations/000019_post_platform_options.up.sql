-- What only one platform knows about a post: YouTube's title and privacy, TikTok's mode. Additive only: existing rows get
-- {}, no value is read or converted. A busy table makes this migration fail unchanged after 5 s instead of blocking publishing.
SET LOCAL lock_timeout = '5s';
ALTER TABLE posts ADD COLUMN IF NOT EXISTS platform_options JSONB NOT NULL DEFAULT '{}'::jsonb;
