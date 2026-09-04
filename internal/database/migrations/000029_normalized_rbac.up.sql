-- Normalize authorization policy without breaking the legacy role columns.
-- The typed binding tables remain the source of referential integrity; role_id
-- lets policy and assignments evolve beyond the user_role enum.

CREATE TYPE rbac_scope AS ENUM ('instance', 'project', 'share');

CREATE TABLE rbac_roles (
    id                         UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    slug                       VARCHAR(100) NOT NULL,
    scope                      rbac_scope NOT NULL,
    display_name               VARCHAR(255) NOT NULL,
    description                TEXT NOT NULL DEFAULT '',
    rank                       INTEGER NOT NULL DEFAULT 0 CHECK (rank >= 0),
    is_builtin                 BOOLEAN NOT NULL DEFAULT FALSE,
    created_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (scope, slug)
);

CREATE TABLE rbac_permissions (
    id           UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    slug         VARCHAR(100) NOT NULL UNIQUE,
    display_name VARCHAR(255) NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE rbac_permission_scopes (
    permission_id UUID NOT NULL REFERENCES rbac_permissions(id) ON DELETE CASCADE,
    scope         rbac_scope NOT NULL,
    PRIMARY KEY (permission_id, scope)
);

CREATE TABLE rbac_role_permissions (
    role_id       UUID NOT NULL REFERENCES rbac_roles(id) ON DELETE CASCADE,
    permission_id UUID NOT NULL REFERENCES rbac_permissions(id) ON DELETE CASCADE,
    PRIMARY KEY (role_id, permission_id)
);

-- Role scope is immutable, and every grant must be valid for that scope. The
-- application validates this too, but the database is the final authority for
-- imports, maintenance scripts, and future code paths.
CREATE OR REPLACE FUNCTION rbac_enforce_permission_scope()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM rbac_roles rr
        JOIN rbac_permission_scopes rps
          ON rps.permission_id = NEW.permission_id
         AND rps.scope = rr.scope
        WHERE rr.id = NEW.role_id
    ) THEN
        RAISE EXCEPTION 'permission is not valid for the role scope';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER rbac_role_permissions_scope
BEFORE INSERT OR UPDATE ON rbac_role_permissions
FOR EACH ROW EXECUTE FUNCTION rbac_enforce_permission_scope();

INSERT INTO rbac_roles
    (slug, scope, display_name, description, rank, is_builtin)
VALUES
    ('viewer', 'project', 'Viewer', 'Can view and download project resources.', 1, TRUE),
    ('viewer', 'share', 'Viewer', 'Can view and download shared resources.', 1, TRUE),
    ('uploader', 'share', 'Uploader', 'Can add content without changing existing content.', 2, TRUE),
    ('editor', 'project', 'Editor', 'Can create and modify project content.', 3, TRUE),
    ('editor', 'share', 'Editor', 'Can modify resources within a share grant.', 3, TRUE),
    ('admin', 'project', 'Admin', 'Can administer a project and its membership.', 4, TRUE);

INSERT INTO rbac_permissions (slug, display_name, description)
VALUES
    ('project.create', 'Create projects', 'Create a project in this instance.'),
    ('project.read', 'View project', 'View a project metadata and contents.'),
    ('project.update', 'Edit project', 'Change a project name or description.'),
    ('project.delete', 'Delete project', 'Delete a project and retained data.'),
    ('member.read', 'View members', 'View project membership.'),
    ('member.manage', 'Manage members', 'Add, remove, or change project members.'),
    ('folder.read', 'View folders', 'View folders and their contents.'),
    ('folder.create', 'Create folders', 'Create folders below the granted scope.'),
    ('folder.rename', 'Rename folders', 'Rename folders below the granted scope.'),
    ('folder.move', 'Move folders', 'Move folders within a project.'),
    ('folder.retention.edit', 'Edit folder retention', 'Set a folder retention policy.'),
    ('folder.delete', 'Delete folders', 'Move folders to trash.'),
    ('file.read', 'View files', 'View file metadata and previews.'),
    ('file.download', 'Download files', 'Download file bytes.'),
    ('file.upload', 'Upload files', 'Upload files below the granted scope.'),
    ('file.rename', 'Rename files', 'Rename files below the granted scope.'),
    ('file.move', 'Move files', 'Move files within a project.'),
    ('file.metadata.edit', 'Edit file metadata', 'Change file expiry or metadata.'),
    ('file.delete', 'Delete files', 'Move files to trash.'),
    ('share.manage', 'Manage sharing', 'Create, change, or revoke shares.'),
    ('audit.read', 'View audit log', 'View a project audit log.'),
    ('trash.read', 'View trash', 'View recoverable deleted items.'),
    ('trash.restore', 'Restore trash', 'Restore deleted items.'),
    ('trash.purge', 'Purge trash', 'Permanently delete retained items.'),
    ('token.manage_self', 'Manage own tokens', 'Manage personal access tokens.'),
    ('instance.user.read', 'View users', 'View users in this instance.'),
    ('instance.user.manage', 'Manage users', 'Create, edit, or disable users.'),
    ('instance.group.read', 'View groups', 'View groups in this instance.'),
    ('instance.group.manage', 'Manage groups', 'Manage groups and memberships.'),
    ('instance.service_account.manage', 'Manage service accounts', 'Manage service accounts.'),
    ('instance.settings.manage', 'Manage settings', 'Change instance settings.'),
    ('instance.job.manage', 'Manage jobs', 'Inspect and control background jobs.'),
    ('instance.audit.read', 'View instance audit log', 'View instance-wide audit events.');

INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'instance' FROM rbac_permissions
WHERE slug IN (
    'project.create', 'token.manage_self', 'instance.user.read', 'instance.user.manage',
    'instance.group.read', 'instance.group.manage', 'instance.service_account.manage',
    'instance.settings.manage', 'instance.job.manage', 'instance.audit.read'
);
INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'project' FROM rbac_permissions
WHERE slug IN (
    'project.read', 'project.update', 'project.delete', 'member.read', 'member.manage',
    'folder.read', 'folder.create', 'folder.rename', 'folder.move', 'folder.retention.edit',
    'folder.delete', 'file.read', 'file.download', 'file.upload', 'file.rename',
    'file.move', 'file.metadata.edit', 'file.delete', 'share.manage', 'audit.read',
    'trash.read', 'trash.restore', 'trash.purge'
);
INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'share' FROM rbac_permissions
WHERE slug IN (
    'folder.read', 'folder.create', 'file.read', 'file.download', 'file.upload',
    'file.rename', 'file.delete'
);

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('project.read', 'member.read', 'folder.read', 'file.read', 'file.download', 'trash.read')
WHERE rr.slug = 'viewer' AND rr.scope = 'project';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('folder.read', 'file.read', 'file.download', 'file.upload', 'folder.create')
WHERE rr.slug = 'uploader' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('folder.read', 'file.read', 'file.download')
WHERE rr.slug = 'viewer' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'project.read', 'project.update', 'member.read', 'folder.read', 'folder.create',
    'folder.rename', 'folder.move', 'folder.retention.edit', 'folder.delete',
    'file.read', 'file.download', 'file.upload', 'file.rename', 'file.move',
    'file.metadata.edit', 'file.delete', 'share.manage', 'trash.read', 'trash.restore'
)
WHERE rr.slug = 'editor' AND rr.scope = 'project';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'folder.read', 'folder.create', 'file.read', 'file.download', 'file.upload',
    'file.rename', 'file.delete'
)
WHERE rr.slug = 'editor' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'project.read', 'project.update', 'project.delete', 'member.read', 'member.manage',
    'folder.read', 'folder.create', 'folder.rename', 'folder.move', 'folder.retention.edit',
    'folder.delete', 'file.read', 'file.download', 'file.upload', 'file.rename',
    'file.move', 'file.metadata.edit', 'file.delete', 'share.manage', 'audit.read',
    'trash.read', 'trash.restore', 'trash.purge'
)
WHERE rr.slug = 'admin' AND rr.scope = 'project';

ALTER TABLE project_members ADD COLUMN role_id UUID;
ALTER TABLE team_project_access ADD COLUMN role_id UUID;
ALTER TABLE share_grants ADD COLUMN role_id UUID;

UPDATE project_members pm
SET role_id = rr.id
FROM rbac_roles rr
WHERE rr.slug = pm.role::text AND rr.scope = 'project';

UPDATE team_project_access tpa
SET role_id = rr.id
FROM rbac_roles rr
WHERE rr.slug = tpa.role::text AND rr.scope = 'project';

UPDATE share_grants sg
SET role_id = rr.id
FROM rbac_roles rr
WHERE rr.slug = sg.role::text AND rr.scope = 'share';

ALTER TABLE project_members
    ALTER COLUMN role_id SET NOT NULL,
    ADD CONSTRAINT project_members_role_id_fkey
        FOREIGN KEY (role_id) REFERENCES rbac_roles(id);
ALTER TABLE team_project_access
    ALTER COLUMN role_id SET NOT NULL,
    ADD CONSTRAINT team_project_access_role_id_fkey
        FOREIGN KEY (role_id) REFERENCES rbac_roles(id);
ALTER TABLE share_grants
    ALTER COLUMN role_id SET NOT NULL,
    ADD CONSTRAINT share_grants_role_id_fkey
        FOREIGN KEY (role_id) REFERENCES rbac_roles(id);

CREATE INDEX idx_project_members_role ON project_members(role_id);
CREATE INDEX idx_team_project_access_role ON team_project_access(role_id);
CREATE INDEX idx_share_grants_role ON share_grants(role_id);

-- Existing application versions still write the user_role compatibility
-- column. New versions may write role_id. Whichever column changed is treated
-- as authoritative, and custom roles safely degrade to legacy viewer behavior.
CREATE OR REPLACE FUNCTION rbac_sync_legacy_role()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    normalized_slug TEXT;
    normalized_role UUID;
    normalized_scope rbac_scope;
BEGIN
    IF TG_OP = 'UPDATE'
       AND NEW.role IS DISTINCT FROM OLD.role
       AND NEW.role_id IS NOT DISTINCT FROM OLD.role_id THEN
        SELECT id INTO normalized_role
        FROM rbac_roles
        WHERE slug = NEW.role::text
          AND scope = CASE TG_TABLE_NAME
              WHEN 'share_grants' THEN 'share'::rbac_scope
              ELSE 'project'::rbac_scope
          END;
        IF normalized_role IS NULL THEN
            RAISE EXCEPTION 'unknown RBAC role %', NEW.role;
        END IF;
        NEW.role_id := normalized_role;
    ELSIF NEW.role_id IS NULL THEN
        SELECT id INTO normalized_role
        FROM rbac_roles
        WHERE slug = NEW.role::text
          AND scope = CASE TG_TABLE_NAME
              WHEN 'share_grants' THEN 'share'::rbac_scope
              ELSE 'project'::rbac_scope
          END;
        IF normalized_role IS NULL THEN
            RAISE EXCEPTION 'unknown RBAC role %', NEW.role;
        END IF;
        NEW.role_id := normalized_role;
    END IF;

    SELECT slug, scope INTO normalized_slug, normalized_scope
    FROM rbac_roles
    WHERE id = NEW.role_id;
    IF normalized_slug IS NULL THEN
        RAISE EXCEPTION 'unknown RBAC role id %', NEW.role_id;
    END IF;

    IF normalized_slug IN ('viewer', 'uploader', 'editor', 'admin') THEN
        NEW.role := normalized_slug::user_role;
    ELSE
        NEW.role := 'viewer';
    END IF;

    IF (TG_TABLE_NAME IN ('project_members', 'team_project_access') AND normalized_scope <> 'project')
       OR (TG_TABLE_NAME = 'share_grants' AND normalized_scope <> 'share') THEN
        RAISE EXCEPTION 'RBAC role % cannot be assigned to %', normalized_slug, TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_members_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON project_members
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();
CREATE TRIGGER team_project_access_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON team_project_access
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();
CREATE TRIGGER share_grants_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON share_grants
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();
