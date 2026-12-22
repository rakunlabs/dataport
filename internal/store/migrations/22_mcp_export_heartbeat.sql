-- Updated while an export is written; one whose heartbeat stopped was cut
-- off. 0 is an export of a version that wrote none.
ALTER TABLE ${TABLE_PREFIX}mcp_exports ADD COLUMN heartbeat_at BIGINT NOT NULL DEFAULT 0;
