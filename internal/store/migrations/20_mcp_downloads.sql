-- Download links MCP agents fetch exports through. Only a hash of the link
-- is kept; a link opens once and expires within minutes. request holds what
-- the export runs, checked again when the link is opened.
CREATE TABLE ${TABLE_PREFIX}mcp_downloads (
    key_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}users(id) ON DELETE CASCADE,
    token_id TEXT NOT NULL,
    connection_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}connections(id) ON DELETE CASCADE,
    request TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);
