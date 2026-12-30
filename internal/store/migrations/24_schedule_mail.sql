-- The emails a schedule sends, as JSON: the templates of their subject and
-- text, and whether a completed run sends one too. Empty is the standard one.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN notify_mail TEXT NOT NULL DEFAULT '';
