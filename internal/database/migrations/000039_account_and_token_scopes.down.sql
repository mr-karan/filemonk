INSERT INTO rbac_permissions (slug, display_name, description) VALUES
    ('instance.user.read', 'View users', 'View users in this instance.'),
    ('instance.user.manage', 'Manage users', 'Create, edit, or disable users.'),
    ('instance.group.read', 'View groups', 'View groups in this instance.'),
    ('instance.group.manage', 'Manage groups', 'Manage groups and memberships.'),
    ('instance.service_account.manage', 'Manage service accounts', 'Manage service accounts.'),
    ('instance.settings.manage', 'Manage settings', 'Change instance settings.'),
    ('instance.job.manage', 'Manage jobs', 'Inspect and control background jobs.'),
    ('instance.audit.read', 'View instance audit log', 'View instance-wide audit events.');

INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'instance' FROM rbac_permissions WHERE slug IN (
    'instance.user.read', 'instance.user.manage', 'instance.group.read', 'instance.group.manage',
    'instance.service_account.manage', 'instance.settings.manage', 'instance.job.manage', 'instance.audit.read'
);

-- Earlier binaries cannot enforce scopes. Make surviving credentials unusable.
UPDATE personal_access_tokens SET revoked_at = NOW() WHERE revoked_at IS NULL;
ALTER TABLE personal_access_tokens DROP CONSTRAINT pat_admin_scope,
    DROP COLUMN project_id, DROP COLUMN read_only, DROP COLUMN admin;

ALTER TABLE users DROP COLUMN password_version;
