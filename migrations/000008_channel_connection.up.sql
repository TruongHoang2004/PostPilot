-- ============================================================================
-- Migration: 000008_channel_connection
-- A "connection" is the platform account (e.g. a Facebook user) a workspace used to connect Pages.
-- Pages hang off a connection, so access that dies with one account is visible per account, and a
-- Page can be moved to another connection when a different admin signs in. Also makes a Page
-- belong to at most one workspace.
-- ============================================================================
CREATE TABLE IF NOT EXISTS channel_connections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    platform VARCHAR(32) NOT NULL DEFAULT 'FACEBOOK',
    account_id TEXT NOT NULL,
    account_name TEXT NOT NULL DEFAULT '',
    connected_by_user_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT channel_connections_org_platform_account_key UNIQUE (organization_id, platform, account_id)
);

ALTER TABLE channels ADD COLUMN IF NOT EXISTS connection_id UUID REFERENCES channel_connections(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_channels_connection ON channels(connection_id);

-- One Page, one workspace. Created only when existing data has no duplicates, so the migration
-- never fails on production; the application check (FindChannelOrganization) enforces it either way.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM channels GROUP BY platform, external_id HAVING COUNT(*) > 1) THEN
        CREATE UNIQUE INDEX IF NOT EXISTS channels_platform_external_id_uniq ON channels(platform, external_id);
    ELSE
        RAISE NOTICE 'channels has Pages connected to several workspaces; global unique index skipped';
    END IF;
END $$;
