-- The same for a draft in the library, which may be meant for several platforms. Additive only. A file of its own, so that
-- no transaction locks both tables: a worker that stores a published post locks them the other way round.
SET LOCAL lock_timeout = '5s';
ALTER TABLE library_items ADD COLUMN IF NOT EXISTS platform_options JSONB NOT NULL DEFAULT '{}'::jsonb;
