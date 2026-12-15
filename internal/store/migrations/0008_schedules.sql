-- Phase 6: tasks created on a cron schedule.
CREATE TABLE schedules (
  id              TEXT PRIMARY KEY,
  repository_id   TEXT NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
  title           TEXT NOT NULL,
  instruction     TEXT NOT NULL,
  cron            TEXT NOT NULL,                 -- 5 fields, local time of the Mac
  enabled         INTEGER NOT NULL DEFAULT 1,
  research        INTEGER NOT NULL DEFAULT 1,
  timeout_sec     INTEGER NOT NULL,
  budget_usd      REAL NOT NULL,
  max_iterations  INTEGER NOT NULL,
  next_run_at     TEXT,                          -- NULL when disabled or never due
  last_run_at     TEXT,
  last_task_id    TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);
CREATE INDEX idx_schedules_due ON schedules(enabled, next_run_at);
