-- Users may copy a shared connection into their own connections, without
-- its account; off until an admin allows it for the connection.
ALTER TABLE ${TABLE_PREFIX}connections ADD COLUMN allow_clone INTEGER NOT NULL DEFAULT 0;
