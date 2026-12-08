-- A downgrade would expose existing workspace contents to instance administrators.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM personal_workspace_history)
        OR EXISTS (SELECT 1 FROM projects WHERE personal_owner_id IS NOT NULL)
        OR EXISTS (SELECT 1 FROM users WHERE deactivated_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot downgrade after using personal workspaces or account deactivation';
    END IF;
END
$$;

CREATE OR REPLACE FUNCTION project_limits(target_project uuid)
RETURNS TABLE (storage_quota_bytes bigint, max_file_size_bytes bigint, default_ttl_days integer)
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(p.storage_quota_bytes, team.storage_quota_bytes),
           team.max_file_size_bytes,
           team.default_ttl_days
    FROM projects p
    LEFT JOIN LATERAL (
        SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
               MIN(g.max_file_size_bytes) AS max_file_size_bytes,
               MIN(g.default_ttl_days) AS default_ttl_days
        FROM groups g
        WHERE g.id = p.owner_group_id
           OR g.id IN (SELECT tpa.group_id FROM team_project_access tpa WHERE tpa.project_id = p.id)
    ) team ON TRUE
    WHERE p.id = target_project
$$;

CREATE OR REPLACE VIEW user_project_bindings AS
SELECT p.owner_id AS user_id, p.id AS project_id, rr.id AS role_id
FROM projects p JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
UNION ALL
SELECT pm.user_id, pm.project_id, pm.role_id FROM project_members pm
UNION ALL
SELECT gm.user_id, tpa.project_id, tpa.role_id
FROM team_project_access tpa JOIN group_members gm ON gm.group_id = tpa.group_id;

-- Expand group share grants into per-user bindings without widening the resource scope.
CREATE OR REPLACE VIEW user_grant_bindings AS
SELECT sg.subject_id AS user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg WHERE sg.subject_type = 'user'
UNION ALL
SELECT gm.user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg JOIN group_members gm ON gm.group_id = sg.subject_id
WHERE sg.subject_type = 'group';

DROP VIEW personal_workspace_status;
DROP TABLE personal_workspace_history;
ALTER TABLE projects DROP CONSTRAINT personal_workspace_shape,
    DROP COLUMN personal_retired_at, DROP COLUMN personal_owner_id;
ALTER TABLE users DROP COLUMN deactivated_at;
