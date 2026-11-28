ALTER TABLE users ADD COLUMN password_version BIGINT NOT NULL DEFAULT 0;

ALTER TABLE personal_access_tokens
    ADD COLUMN project_id UUID REFERENCES projects (id) ON DELETE CASCADE,
    ADD COLUMN read_only BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN admin BOOLEAN NOT NULL DEFAULT FALSE,
    ADD CONSTRAINT pat_admin_scope CHECK (NOT admin OR project_id IS NULL);

-- Keep existing project automation writable. New tokens default to read-only.
ALTER TABLE personal_access_tokens ALTER COLUMN read_only SET DEFAULT TRUE;
CREATE INDEX personal_access_tokens_project_id_idx ON personal_access_tokens (project_id) WHERE project_id IS NOT NULL;

DELETE FROM rbac_permissions WHERE slug IN (
    'instance.user.read', 'instance.user.manage', 'instance.group.read', 'instance.group.manage',
    'instance.service_account.manage', 'instance.settings.manage', 'instance.job.manage', 'instance.audit.read'
);
