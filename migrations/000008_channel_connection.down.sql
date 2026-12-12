-- ============================================================================
-- Migration: 000008_channel_connection (DOWN)
-- ============================================================================
DROP INDEX IF EXISTS channels_platform_external_id_uniq;
DROP INDEX IF EXISTS idx_channels_connection;
ALTER TABLE channels DROP COLUMN IF EXISTS connection_id;
DROP TABLE IF EXISTS channel_connections;
