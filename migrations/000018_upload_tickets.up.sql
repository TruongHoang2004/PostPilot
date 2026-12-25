-- Single-use tickets that let an AI client upload one declared file with curl (docs/MCP_SERVER.md).
-- Only the SHA-256 hash is stored. Used and expired rows are kept for a day so the API can say why a
-- ticket was refused.
CREATE TABLE IF NOT EXISTS upload_tickets (
    ticket_hash TEXT PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    file_name VARCHAR(255) NOT NULL,
    mime_type VARCHAR(128) NOT NULL,
    file_size_bytes BIGINT NOT NULL CHECK (file_size_bytes > 0),
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_upload_tickets_expiry ON upload_tickets(expires_at);
