-- Phase 6: tasks created from labelled GitHub issues.
ALTER TABLE repositories ADD COLUMN issue_label TEXT NOT NULL DEFAULT '';
-- source_ref identifies what created the task (e.g. "github.com/o/r#12");
-- unique per repository so an issue is imported at most once.
ALTER TABLE tasks ADD COLUMN source_ref TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX tasks_source_ref ON tasks (repository_id, source_ref) WHERE source_ref <> '';
