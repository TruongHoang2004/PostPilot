DELETE FROM post_comments WHERE library_item_id IS NOT NULL;
DROP INDEX IF EXISTS idx_post_comments_library_item;
ALTER TABLE post_comments DROP CONSTRAINT IF EXISTS post_comments_one_owner;
ALTER TABLE post_comments DROP COLUMN IF EXISTS library_item_id;
ALTER TABLE post_comments ALTER COLUMN post_id SET NOT NULL;
