-- Exports an MCP agent reads back through the MCP connection, in pieces,
-- where the download link's address cannot be reached. The file is kept in
-- chunks, base64 encoded, until it expires within the hour.
CREATE TABLE ${TABLE_PREFIX}mcp_exports (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}users(id) ON DELETE CASCADE,
    token_id TEXT NOT NULL,
    connection_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}connections(id) ON DELETE CASCADE,
    filename TEXT NOT NULL,
    format TEXT NOT NULL,
    bytes BIGINT NOT NULL DEFAULT 0,
    row_count BIGINT NOT NULL DEFAULT 0,
    truncated INTEGER NOT NULL DEFAULT 0,
    chunk_size INTEGER NOT NULL,
    complete INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);

CREATE TABLE ${TABLE_PREFIX}mcp_export_chunks (
    export_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}mcp_exports(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    data TEXT NOT NULL,
    PRIMARY KEY (export_id, seq)
);
