-- How often a failed scheduled run is tried again and after how many minutes;
-- then the attempt that runs or waits, and when it is due (0 for none).
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN retries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN retry_minutes INTEGER NOT NULL DEFAULT 5;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN retry_at BIGINT NOT NULL DEFAULT 0;
-- The last run whose outcome was dealt with, so one lost with its server is
-- reported once.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN settled_run TEXT NOT NULL DEFAULT '';
UPDATE ${TABLE_PREFIX}notebook_schedules SET settled_run = last_run_id;
-- The errors of a run's cells, sealed: only who ran it and admins read them.
ALTER TABLE ${TABLE_PREFIX}notebook_runs ADD COLUMN errors TEXT NOT NULL DEFAULT '';
