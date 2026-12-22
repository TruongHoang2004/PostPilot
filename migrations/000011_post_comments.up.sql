-- Comments the worker posts under a post right after it is published (to boost engagement).
-- A post may have many; each tracks its own outcome and never affects posts.status.
CREATE TABLE IF NOT EXISTS post_comments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    position INT NOT NULL DEFAULT 1,
    content TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'PENDING',
    external_comment_id TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    posted_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_post_comments_post ON post_comments(post_id, position);

-- An attachment of a comment: a reference to an uploaded media asset (the file itself lives in
-- object storage, described by media_assets). The one-attachment-per-comment limit is a domain
-- rule, not a constraint, so platforms that allow more need no migration.
-- The platform copies the file when the comment is posted, so the asset is only needed until then:
-- media_asset_id becomes NULL when the asset is deleted, and trg_media_assets_guard_comments
-- refuses that delete while any comment using it is not POSTED yet.
CREATE TABLE IF NOT EXISTS comment_attachments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    comment_id UUID NOT NULL REFERENCES post_comments(id) ON DELETE CASCADE,
    media_asset_id UUID NULL REFERENCES media_assets(id) ON DELETE SET NULL,
    position INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_comment_attachments_comment ON comment_attachments(comment_id, position);
CREATE INDEX IF NOT EXISTS idx_comment_attachments_asset ON comment_attachments(media_asset_id);

CREATE OR REPLACE FUNCTION guard_media_asset_comment_delete() RETURNS trigger AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM comment_attachments a JOIN post_comments c ON c.id = a.comment_id
        WHERE a.media_asset_id = OLD.id AND c.status <> 'POSTED'
    ) THEN
        RAISE EXCEPTION 'media asset % is attached to a comment that is not posted yet', OLD.id
            USING ERRCODE = 'foreign_key_violation';
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_media_assets_guard_comments ON media_assets;
CREATE TRIGGER trg_media_assets_guard_comments BEFORE DELETE ON media_assets
    FOR EACH ROW EXECUTE FUNCTION guard_media_asset_comment_delete();
