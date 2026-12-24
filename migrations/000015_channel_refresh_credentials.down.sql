-- Loses stored refresh tokens: channels of platforms with expiring tokens must be reconnected afterwards.
ALTER TABLE channels DROP COLUMN IF EXISTS refresh_token_expires_at;
ALTER TABLE channels DROP COLUMN IF EXISTS encrypted_refresh_token;
