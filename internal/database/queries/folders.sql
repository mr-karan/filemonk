-- As in files.sql: every query describing the live tree carries
-- deleted_at IS NULL, and the ones that deliberately do not are marked.

-- name: CreateFolder :one
INSERT INTO folders (id, project_id, parent_id, name, path, default_ttl_days, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetFolderByID :one
SELECT * FROM folders WHERE id = $1 AND deleted_at IS NULL;

-- name: GetFolderByPath :one
SELECT * FROM folders WHERE project_id = $1 AND path = $2 AND deleted_at IS NULL;
-- name: ListFoldersByParent :many
SELECT * FROM folders WHERE project_id = $1 AND parent_id = $2 AND deleted_at IS NULL ORDER BY name;
-- name: GetRootFolderByName :one
SELECT * FROM folders WHERE project_id = $1 AND parent_id IS NULL AND name = $2 AND deleted_at IS NULL;
-- name: GetInheritedTTL :one
WITH RECURSIVE folder_chain AS (
    SELECT f0.id, f0.parent_id, f0.default_ttl_days, 0 AS depth FROM folders f0 WHERE f0.id = $1 AND f0.deleted_at IS NULL
    UNION ALL
    SELECT f.id, f.parent_id, f.default_ttl_days, fc.depth + 1
    FROM folders f
    JOIN folder_chain fc ON f.id = fc.parent_id
    WHERE f.deleted_at IS NULL
)
SELECT default_ttl_days FROM folder_chain WHERE default_ttl_days IS NOT NULL ORDER BY depth ASC LIMIT 1;
