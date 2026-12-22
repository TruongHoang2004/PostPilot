DROP TRIGGER IF EXISTS trg_media_assets_guard_comments ON media_assets;
DROP FUNCTION IF EXISTS guard_media_asset_comment_delete();
DROP TABLE IF EXISTS comment_attachments;
DROP TABLE IF EXISTS post_comments;
