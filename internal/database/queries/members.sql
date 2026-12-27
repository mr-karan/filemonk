-- name: AddProjectMemberWithRoleID :one
INSERT INTO project_members (project_id, user_id, role_id)
SELECT p.id, sqlc.arg(user_id), sqlc.arg(role_id) FROM projects p
WHERE p.id = sqlc.arg(project_id) AND p.personal_owner_id IS NULL
RETURNING *;

-- name: GetProjectMember :one
SELECT pm.*, u.email, u.name as user_name, u.avatar_url,
       rr.slug AS role_slug, rr.display_name AS role_name
FROM project_members pm
JOIN users u ON pm.user_id = u.id
JOIN rbac_roles rr ON rr.id = pm.role_id
WHERE pm.project_id = $1 AND pm.user_id = $2;

-- name: LockProjectMember :one
-- Reads no other column. After waiting for the lock, a join would still use the
-- role from before the wait.
SELECT role_id FROM project_members WHERE project_id = $1 AND user_id = $2 FOR UPDATE;

-- name: UpdateProjectMemberRoleID :one
UPDATE project_members SET role_id = $3 WHERE project_id = $1 AND user_id = $2
RETURNING *;

-- name: RemoveProjectMember :exec
DELETE FROM project_members WHERE project_id = $1 AND user_id = $2;

-- name: ListProjectMembers :many
SELECT pm.*, sqlc.embed(u),
       rr.slug AS role_slug, rr.display_name AS role_name
FROM project_members pm
JOIN users u ON pm.user_id = u.id
JOIN rbac_roles rr ON rr.id = pm.role_id
WHERE pm.project_id = $1
ORDER BY pm.created_at;

-- name: GetEffectiveProjectRole :one
SELECT rr.slug
FROM user_project_bindings b JOIN rbac_roles rr ON rr.id = b.role_id
WHERE b.project_id = sqlc.arg(project_id) AND b.user_id = sqlc.arg(user_id)
ORDER BY rr.rank DESC, rr.display_name, rr.id
LIMIT 1;
