-- Tell when no run of a schedule completed for this many hours (0 for never),
-- counted from the last success or from when the watch began, and once until
-- the next success.
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN alert_after_hours INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN last_success_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN watch_since BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ${TABLE_PREFIX}notebook_schedules ADD COLUMN overdue INTEGER NOT NULL DEFAULT 0;
