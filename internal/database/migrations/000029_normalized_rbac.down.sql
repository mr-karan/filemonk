DROP TRIGGER IF EXISTS project_members_sync_rbac_role ON project_members;
DROP TRIGGER IF EXISTS team_project_access_sync_rbac_role ON team_project_access;
DROP TRIGGER IF EXISTS share_grants_sync_rbac_role ON share_grants;
DROP FUNCTION IF EXISTS rbac_sync_legacy_role();

DROP TRIGGER IF EXISTS rbac_role_permissions_scope ON rbac_role_permissions;
DROP FUNCTION IF EXISTS rbac_enforce_permission_scope();

DROP INDEX IF EXISTS idx_project_members_role;
DROP INDEX IF EXISTS idx_team_project_access_role;
DROP INDEX IF EXISTS idx_share_grants_role;

ALTER TABLE project_members DROP CONSTRAINT IF EXISTS project_members_role_id_fkey;
ALTER TABLE team_project_access DROP CONSTRAINT IF EXISTS team_project_access_role_id_fkey;
ALTER TABLE share_grants DROP CONSTRAINT IF EXISTS share_grants_role_id_fkey;

ALTER TABLE project_members DROP COLUMN IF EXISTS role_id;
ALTER TABLE team_project_access DROP COLUMN IF EXISTS role_id;
ALTER TABLE share_grants DROP COLUMN IF EXISTS role_id;

DROP TABLE IF EXISTS rbac_role_permissions;
DROP TABLE IF EXISTS rbac_permission_scopes;
DROP TABLE IF EXISTS rbac_permissions;
DROP TABLE IF EXISTS rbac_roles;
DROP TYPE IF EXISTS rbac_scope;
