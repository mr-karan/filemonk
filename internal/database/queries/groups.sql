-- name: CreateGroup :one
INSERT INTO groups (id, name, description, created_by)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetGroupByID :one
SELECT * FROM groups WHERE id = $1;

-- name: GetGroupByName :one
SELECT * FROM groups WHERE name = $1;

-- name: GetGroupsByIDs :many
SELECT * FROM groups WHERE id = ANY(sqlc.arg(ids)::uuid[]);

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

-- name: LockGroup :one
-- The key-share lock that a new member takes does not wait for this one.
SELECT * FROM groups WHERE id = $1 FOR NO KEY UPDATE;

-- name: UpdateGroup :one
UPDATE groups
SET name = COALESCE(sqlc.narg(name), name), description = COALESCE(sqlc.narg(description), description),
    storage_quota_bytes = CASE WHEN sqlc.arg(set_limits)::boolean THEN sqlc.narg(storage_quota_bytes) ELSE storage_quota_bytes END,
    max_file_size_bytes = CASE WHEN sqlc.arg(set_limits) THEN sqlc.narg(max_file_size_bytes) ELSE max_file_size_bytes END,
    default_ttl_days = CASE WHEN sqlc.arg(set_limits) THEN sqlc.narg(default_ttl_days) ELSE default_ttl_days END,
    updated_at = NOW()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: DeleteGroup :exec
DELETE FROM groups WHERE id = $1;

-- name: AddGroupMember :one
WITH added AS (
    INSERT INTO group_members (group_id, user_id) VALUES ($1, $2)
    RETURNING group_id, user_id
)
SELECT g.name AS group_name, u.name, u.email
FROM added JOIN groups g ON g.id = added.group_id JOIN users u ON u.id = added.user_id;

-- name: RemoveGroupMember :one
WITH removed AS (
    DELETE FROM group_members WHERE group_id = $1 AND user_id = $2
    RETURNING group_id, user_id
)
SELECT g.name AS group_name, u.name, u.email
FROM removed JOIN groups g ON g.id = removed.group_id JOIN users u ON u.id = removed.user_id;

-- name: ListGroupMembers :many
SELECT u.*
FROM users u
JOIN group_members gm ON u.id = gm.user_id
WHERE gm.group_id = $1 AND u.deleted_at IS NULL
ORDER BY u.name;

-- name: ListGroupMemberPreviews :many
SELECT group_id, name, email, member_count
FROM (
    SELECT gm.group_id, u.name, u.email,
           COUNT(*) OVER (PARTITION BY gm.group_id) AS member_count,
           ROW_NUMBER() OVER (PARTITION BY gm.group_id ORDER BY u.name, u.id) AS position
    FROM users u
    JOIN group_members gm ON u.id = gm.user_id
    WHERE gm.group_id = ANY(sqlc.arg(group_ids)::uuid[]) AND u.deleted_at IS NULL
) ranked
WHERE position <= 5
ORDER BY group_id, position;

-- name: ListGroupsForUsers :many
SELECT gm.user_id, g.id, g.name
FROM group_members gm JOIN groups g ON g.id = gm.group_id
WHERE gm.user_id = ANY(sqlc.arg(user_ids)::uuid[])
ORDER BY g.name;

-- name: AddUserToGroups :exec
INSERT INTO group_members (group_id, user_id)
SELECT group_id, sqlc.arg(user_id)::uuid FROM unnest(sqlc.arg(group_ids)::uuid[]) AS group_id
ON CONFLICT DO NOTHING;

-- name: RemoveUserFromOtherGroups :exec
DELETE FROM group_members
WHERE user_id = sqlc.arg(user_id) AND NOT (group_id = ANY(sqlc.arg(group_ids)::uuid[]));

-- name: ListTeamProjects :many
SELECT sqlc.embed(p), COALESCE(p.owner_group_id = $1::uuid, FALSE)::boolean AS owned,
       tpa.role_id, rr.slug AS role_slug, rr.display_name AS role_name
FROM projects p
LEFT JOIN team_project_access tpa ON tpa.project_id = p.id AND tpa.group_id = $1::uuid
LEFT JOIN rbac_roles rr ON rr.id = tpa.role_id
WHERE p.personal_owner_id IS NULL AND (p.owner_group_id = $1::uuid OR tpa.group_id = $1::uuid)
ORDER BY p.name;

-- name: GetTeamProjectRole :one
SELECT rr.id, rr.slug
FROM team_project_access tpa JOIN rbac_roles rr ON rr.id = tpa.role_id
WHERE tpa.group_id = $1 AND tpa.project_id = $2;

-- name: GrantTeamProjectAccessWithRoleID :execrows
INSERT INTO team_project_access (group_id, project_id, role_id)
SELECT sqlc.arg(group_id), p.id, sqlc.arg(role_id) FROM projects p
WHERE p.id = sqlc.arg(project_id) AND p.personal_owner_id IS NULL
ON CONFLICT (group_id, project_id) DO UPDATE SET role_id = EXCLUDED.role_id;

-- name: RevokeTeamProjectAccess :exec
DELETE FROM team_project_access WHERE group_id = $1 AND project_id = $2;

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
