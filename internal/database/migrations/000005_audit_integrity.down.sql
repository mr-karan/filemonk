DROP INDEX IF EXISTS idx_audit_logs_created_at;

ALTER TABLE audit_logs DROP COLUMN IF EXISTS actor_label;
ALTER TABLE audit_logs DROP COLUMN IF EXISTS project_label;

-- Rows with no project cannot be represented by the old schema; drop them
-- before restoring the NOT NULL constraint.
DELETE FROM audit_logs WHERE project_id IS NULL;

ALTER TABLE audit_logs DROP CONSTRAINT audit_logs_project_id_fkey;
ALTER TABLE audit_logs
    ADD CONSTRAINT audit_logs_project_id_fkey
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE;

ALTER TABLE audit_logs ALTER COLUMN project_id SET NOT NULL;
ALTER TABLE audit_logs ALTER COLUMN resource_id SET NOT NULL;
ALTER TABLE audit_logs ALTER COLUMN resource_type SET NOT NULL;
