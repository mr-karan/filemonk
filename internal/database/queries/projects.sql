-- name: CreateProject :one
INSERT INTO projects (id, name, slug, description, owner_id, storage_backend, storage_quota_bytes, owner_group_id, created_by_user_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetProjectByID :one
SELECT * FROM projects WHERE id = $1;

-- name: GetProjectBySlug :one
SELECT * FROM projects WHERE slug = $1;

-- name: UpdateProject :one
UPDATE projects
SET name = $2, description = $3, storage_backend = $4, storage_quota_bytes = $5, owner_group_id = $6, updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: DeleteProject :exec
DELETE FROM projects WHERE id = $1;

-- name: ListProjects :many
SELECT * FROM projects ORDER BY created_at DESC LIMIT $1 OFFSET $2;
