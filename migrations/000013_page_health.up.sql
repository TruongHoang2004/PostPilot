-- Page health (per-Page statistics). Version 000013 leaves 000012 free for the library comments branch.

-- One audience snapshot per Page per UTC day; the collector overwrites the day's row on every run.
CREATE TABLE IF NOT EXISTS channel_daily_stats (
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    stat_date DATE NOT NULL,
    followers_count INT NOT NULL DEFAULT 0,
    fan_count INT NOT NULL DEFAULT 0,
    captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_id, stat_date)
);
CREATE INDEX IF NOT EXISTS idx_channel_daily_stats_org ON channel_daily_stats(organization_id, channel_id, stat_date DESC);

-- Latest engagement of a published post as read from the platform. missing_checks counts consecutive
-- checks where the platform said the post no longer exists; missing_since is set once that is confirmed.
-- comments excludes the comments PostPilot posted itself.
CREATE TABLE IF NOT EXISTS post_stats (
    post_id UUID PRIMARY KEY REFERENCES posts(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    channel_id UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    reactions INT NOT NULL DEFAULT 0,
    comments INT NOT NULL DEFAULT 0,
    shares INT NOT NULL DEFAULT 0,
    missing_checks INT NOT NULL DEFAULT 0,
    missing_since TIMESTAMPTZ NULL,
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_post_stats_channel ON post_stats(organization_id, channel_id);
