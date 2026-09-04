-- name: CreateGroup :one
INSERT INTO groups (id, name, description, created_by)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetGroupByID :one
SELECT * FROM groups WHERE id = $1;

-- name: CountGroups :one
SELECT COUNT(*) FROM groups;

-- name: CountGroupsByName :one
SELECT COUNT(*) FROM groups WHERE name ILIKE $1;

-- name: ListGroups :many
SELECT * FROM groups
ORDER BY name
LIMIT $1 OFFSET $2;

-- name: ListGroupsByName :many
SELECT * FROM groups
WHERE name ILIKE $1
ORDER BY name
LIMIT $2 OFFSET $3;
-- name: UpdateGroup :one
UPDATE groups
SET name = $2, description = $3,
    storage_quota_bytes = $4, max_file_size_bytes = $5, default_ttl_days = $6,
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: DeleteGroup :exec
DELETE FROM groups WHERE id = $1;
-- name: AddGroupMember :exec
INSERT INTO group_members (group_id, user_id) VALUES ($1, $2);

-- name: RemoveGroupMember :exec
DELETE FROM group_members WHERE group_id = $1 AND user_id = $2;

-- name: ListGroupMembers :many
SELECT u.id, u.email, u.name, u.avatar_url, u.password_hash,
       u.oidc_provider, u.oidc_subject, u.is_admin, u.is_service_account,
       u.created_at, u.updated_at, u.last_sign_in_at, u.deleted_at
FROM users u
JOIN group_members gm ON u.id = gm.user_id
WHERE gm.group_id = $1 AND u.deleted_at IS NULL
ORDER BY u.name;

-- name: ListGroupMembersForGroups :many
SELECT gm.group_id, u.id, u.email, u.name, u.avatar_url, u.password_hash,
       u.oidc_provider, u.oidc_subject, u.is_admin, u.is_service_account,
       u.created_at, u.updated_at, u.last_sign_in_at, u.deleted_at
FROM users u
JOIN group_members gm ON u.id = gm.user_id
WHERE gm.group_id = ANY($1::uuid[]) AND u.deleted_at IS NULL
ORDER BY gm.group_id, u.name;

-- name: ListTeamProjects :many
SELECT p.*, p.owner_group_id = $1::uuid AS owned,
       tpa.role_id, rr.slug AS role_slug, rr.display_name AS role_name
FROM projects p
LEFT JOIN team_project_access tpa ON tpa.project_id = p.id AND tpa.group_id = $1::uuid
LEFT JOIN rbac_roles rr ON rr.id = tpa.role_id
WHERE p.owner_group_id = $1::uuid OR tpa.group_id = $1::uuid
ORDER BY p.name;

-- name: GrantTeamProjectAccess :exec
INSERT INTO team_project_access (group_id, project_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (group_id, project_id) DO UPDATE SET role = EXCLUDED.role;

-- name: GrantTeamProjectAccessWithRoleID :exec
INSERT INTO team_project_access (group_id, project_id, role_id)
VALUES ($1, $2, $3)
ON CONFLICT (group_id, project_id) DO UPDATE SET role_id = EXCLUDED.role_id;

-- name: RevokeTeamProjectAccess :exec
DELETE FROM team_project_access WHERE group_id = $1 AND project_id = $2;

-- name: SetProjectOwnerGroup :execrows
UPDATE projects SET owner_group_id = $2, updated_at = NOW() WHERE id = $1;

-- name: GetGroupIDByName :one
SELECT id FROM groups WHERE name = $1;

-- name: CreateEveryoneGroup :one
INSERT INTO groups (name, description, created_by)
VALUES ('Everyone', 'Everybody with an account on this instance.', $1)
RETURNING id;

-- name: AddAllHumanUsersToGroup :exec
INSERT INTO group_members (group_id, user_id)
SELECT $1, u.id FROM users u
WHERE u.is_service_account = FALSE
ON CONFLICT DO NOTHING;
