-- Audit rows are immutable historical facts, not child records of their
-- subjects. Foreign keys made asynchronous writes race project/account
-- deletion and either fail or rewrite the history through ON DELETE SET NULL.
ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS audit_logs_project_id_fkey;
ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS audit_logs_user_id_fkey;
