-- Phase 6: approval before delivery (push / PR / completion).
ALTER TABLE repositories ADD COLUMN require_approval INTEGER NOT NULL DEFAULT 0;

CREATE TABLE approvals (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  attempt     INTEGER NOT NULL,
  decision    TEXT NOT NULL CHECK (decision IN ('approved', 'rejected')),
  commit_sha  TEXT NOT NULL,     -- the commit that was approved or rejected
  comment     TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL,
  created_at  TEXT NOT NULL
);
CREATE INDEX idx_approvals_task ON approvals(task_id, attempt, id);
