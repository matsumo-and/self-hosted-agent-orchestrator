-- Phase 4: commit / push / draft PR by the orchestrator, and worktree cleanup.
ALTER TABLE repositories ADD COLUMN create_pr INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN commit_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN worktree_removed_at TEXT;
