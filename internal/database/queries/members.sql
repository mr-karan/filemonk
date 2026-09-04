-- name: AddProjectMember :one
INSERT INTO project_members (project_id, user_id, role)
VALUES ($1, $2, $3)
RETURNING *;

-- name: AddProjectMemberWithRoleID :one
INSERT INTO project_members (project_id, user_id, role_id)
VALUES ($1, $2, $3)
RETURNING *;

-- name: GetProjectMember :one
SELECT pm.*, u.email, u.name as user_name, u.avatar_url,
       rr.slug AS role_slug, rr.display_name AS role_name
FROM project_members pm
JOIN users u ON pm.user_id = u.id
JOIN rbac_roles rr ON rr.id = pm.role_id
WHERE pm.project_id = $1 AND pm.user_id = $2;

-- name: UpdateProjectMemberRole :one
UPDATE project_members SET role = $3 WHERE project_id = $1 AND user_id = $2
RETURNING *;

-- name: UpdateProjectMemberRoleID :one
UPDATE project_members SET role_id = $3 WHERE project_id = $1 AND user_id = $2
RETURNING *;

-- name: RemoveProjectMember :exec
DELETE FROM project_members WHERE project_id = $1 AND user_id = $2;

-- name: ListProjectMembers :many
SELECT pm.*, u.email, u.name as user_name, u.avatar_url, u.is_admin,
       rr.slug AS role_slug, rr.display_name AS role_name
FROM project_members pm
JOIN users u ON pm.user_id = u.id
JOIN rbac_roles rr ON rr.id = pm.role_id
WHERE pm.project_id = $1
ORDER BY pm.created_at;

-- name: GetEffectiveProjectRole :one
SELECT role FROM (
  SELECT pm.role FROM project_members pm WHERE pm.project_id = $1 AND pm.user_id = $2
  UNION ALL
  SELECT tpa.role FROM team_project_access tpa
  JOIN group_members gm ON gm.group_id = tpa.group_id
  WHERE tpa.project_id = $1 AND gm.user_id = $2
) AS roles
ORDER BY CASE role WHEN 'admin' THEN 4 WHEN 'editor' THEN 3 WHEN 'uploader' THEN 2 WHEN 'viewer' THEN 1 ELSE 0 END DESC
LIMIT 1;
