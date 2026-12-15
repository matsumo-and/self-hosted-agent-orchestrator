-- Phase 2: optional read-only research phase before implementation.
ALTER TABLE tasks ADD COLUMN research INTEGER NOT NULL DEFAULT 0; -- existing tasks keep their Phase 1 behaviour; the API always sets it
-- The plan produced by the research phase (redacted, truncated).
ALTER TABLE tasks ADD COLUMN plan TEXT NOT NULL DEFAULT '';
