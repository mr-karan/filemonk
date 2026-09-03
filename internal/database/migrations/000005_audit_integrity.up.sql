-- Make the audit log survive the things it records.
--
-- Three defects in the original design:
--
--   1. project_id was NOT NULL, so instance-scoped events (settings changes,
--      user administration) could not be recorded at all.
--   2. The foreign key cascaded, so deleting a project silently destroyed its
--      entire audit history — the exact record you need after a deletion.
--   3. project.delete entries were written after the row was gone and failed
--      the foreign key every time. The audit service logs and swallows write
--      errors, so those events were lost without a trace in the UI.
--
-- An audit record must outlive its subject, so identifying labels are
-- denormalised: the row stays readable after the project or user is gone.

ALTER TABLE audit_logs ALTER COLUMN project_id DROP NOT NULL;

ALTER TABLE audit_logs DROP CONSTRAINT audit_logs_project_id_fkey;
ALTER TABLE audit_logs
    ADD CONSTRAINT audit_logs_project_id_fkey
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE SET NULL;

-- Labels captured at write time, so a record still names its actor and
-- project after either is deleted.
ALTER TABLE audit_logs ADD COLUMN project_label TEXT;
ALTER TABLE audit_logs ADD COLUMN actor_label   TEXT;

-- resource_id is optional for events that aren't about one resource.
ALTER TABLE audit_logs ALTER COLUMN resource_id DROP NOT NULL;
ALTER TABLE audit_logs ALTER COLUMN resource_type DROP NOT NULL;

-- Supports the instance-wide audit view, which orders by time across every
-- project (including rows whose project is now null).
CREATE INDEX idx_audit_logs_created_at ON audit_logs(created_at DESC);
