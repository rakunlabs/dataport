-- A service user cannot sign in; it only gives scheduled notebooks an
-- identity with grants of its own. Set when the user is created.
ALTER TABLE ${TABLE_PREFIX}users ADD COLUMN service INTEGER NOT NULL DEFAULT 0;
-- The service user a schedule runs as; empty runs as the user who saved it.
-- An admin approves one published version for it: another one does not run
-- with the service user's access until an admin saves the schedule again.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN run_as TEXT NOT NULL DEFAULT '';
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN run_as_version INTEGER NOT NULL DEFAULT 0;
-- Addresses told about a failed run besides the server's own, as a JSON list.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN notify_emails TEXT NOT NULL DEFAULT '[]';
-- Whether its runs may change every row of a table, which nobody confirms.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN allow_every_row INTEGER NOT NULL DEFAULT 0;
-- A write a program waits to have confirmed: its key, the sealed question
-- and the answer. Empty while nothing is asked.
ALTER TABLE ${TABLE_PREFIX}notebook_runs ADD COLUMN ask_key TEXT NOT NULL DEFAULT '';
ALTER TABLE ${TABLE_PREFIX}notebook_runs ADD COLUMN ask TEXT NOT NULL DEFAULT '';
ALTER TABLE ${TABLE_PREFIX}notebook_runs ADD COLUMN answer TEXT NOT NULL DEFAULT '';
