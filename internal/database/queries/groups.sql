-- name: CreateGroup :one
INSERT INTO groups (id, name, description, created_by)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetGroupByID :one
SELECT * FROM groups WHERE id = $1;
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
