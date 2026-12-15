-- Cron schedules that run a notebook in the background with the access of
-- the user who saved them. A notebook may have several.
CREATE TABLE ${TABLE_PREFIX}notebook_schedules (
    id TEXT PRIMARY KEY,
    notebook_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}notebooks(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES ${TABLE_PREFIX}users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    cron_spec TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    -- Run the published snapshot rather than the draft.
    published INTEGER NOT NULL DEFAULT 1,
    -- Parameter values as a JSON object.
    inputs TEXT NOT NULL DEFAULT '{}',
    -- The latest scheduled time claimed by a replica, in Unix milliseconds;
    -- a slot runs once, on whichever replica claims it first.
    last_slot BIGINT NOT NULL DEFAULT 0,
    last_run_id TEXT NOT NULL DEFAULT '',
    last_run_at BIGINT NOT NULL DEFAULT 0,
    -- Why the latest run did not start; empty when it started.
    last_error TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL
);
CREATE INDEX ${TABLE_PREFIX}notebook_schedules_notebook_idx ON ${TABLE_PREFIX}notebook_schedules(notebook_id);
CREATE INDEX ${TABLE_PREFIX}notebook_schedules_user_idx ON ${TABLE_PREFIX}notebook_schedules(user_id);
