-- What the programs of a notebook remember between runs, sealed as one JSON
-- object. The version keeps runs from overwriting each other.
CREATE TABLE ${TABLE_PREFIX}notebook_state (
    notebook_id TEXT PRIMARY KEY REFERENCES ${TABLE_PREFIX}notebooks(id) ON DELETE CASCADE,
    value_enc TEXT NOT NULL DEFAULT '',
    version BIGINT NOT NULL DEFAULT 1,
    updated_at BIGINT NOT NULL
);
-- What the programs of a run printed, sealed as its errors are.
ALTER TABLE ${TABLE_PREFIX}notebook_runs ADD COLUMN output TEXT NOT NULL DEFAULT '';
