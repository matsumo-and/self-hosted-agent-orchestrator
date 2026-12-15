-- Phase 2: log retention. Set when a task's logs were deleted after the
-- retention period; the task itself and its events are kept.
ALTER TABLE tasks ADD COLUMN logs_purged_at TEXT;
