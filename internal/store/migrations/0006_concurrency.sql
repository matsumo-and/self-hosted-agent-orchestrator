-- Phase 6: per-repository concurrency limit. The concurrency limit itself is
-- stored in settings (key max_workers) when changed from the UI.
ALTER TABLE repositories ADD COLUMN max_concurrent INTEGER NOT NULL DEFAULT 0;
