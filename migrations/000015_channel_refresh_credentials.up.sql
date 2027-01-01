-- Expiring credentials (YouTube, TikTok): the refresh token lives on the channel next to its access token.
-- Additive only: existing rows get '' and NULL, no value is read or converted. token_expires_at exists since
-- 000001 and holds the access token's expiry; NULL means no known expiry (Facebook Page tokens).
ALTER TABLE channels ADD COLUMN IF NOT EXISTS encrypted_refresh_token TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN IF NOT EXISTS refresh_token_expires_at TIMESTAMPTZ NULL;
