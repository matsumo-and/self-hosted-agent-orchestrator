-- Phase 2: how far each output file of an execution has been persisted to
-- log_entries, so an adopted agent's log is resumed without duplicates.
ALTER TABLE executions ADD COLUMN stdout_offset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE executions ADD COLUMN stderr_offset INTEGER NOT NULL DEFAULT 0;
