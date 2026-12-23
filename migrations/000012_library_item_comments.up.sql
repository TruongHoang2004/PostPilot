-- A comment belongs to exactly one owner: a post (posted after publishing) or a content-library item
-- (a template copied into new post comments when the item is scheduled). Library comments stay PENDING,
-- so trg_media_assets_guard_comments also protects the images they reference.
ALTER TABLE post_comments ALTER COLUMN post_id DROP NOT NULL;
ALTER TABLE post_comments ADD COLUMN IF NOT EXISTS library_item_id UUID NULL REFERENCES library_items(id) ON DELETE CASCADE;
ALTER TABLE post_comments DROP CONSTRAINT IF EXISTS post_comments_one_owner;
ALTER TABLE post_comments ADD CONSTRAINT post_comments_one_owner CHECK ((post_id IS NULL) <> (library_item_id IS NULL));
CREATE INDEX IF NOT EXISTS idx_post_comments_library_item ON post_comments(library_item_id, position) WHERE library_item_id IS NOT NULL;
