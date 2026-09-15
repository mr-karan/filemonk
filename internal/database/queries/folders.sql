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

-- name: LockProjectForFolderMutation :exec
-- trash-exempt: advisory lock does not read application rows.
SELECT pg_advisory_xact_lock($1, hashtext($2::text));

-- name: GetParentPathForUpdate :one
SELECT path FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL
FOR UPDATE;

-- name: GetParentPathForCreate :one
SELECT path FROM folders WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: ListRootFolders :many
SELECT * FROM folders
WHERE project_id = $1 AND parent_id IS NULL AND name != '' AND deleted_at IS NULL
ORDER BY name;

-- name: GetFolderTree :many
WITH RECURSIVE root_info AS (
    SELECT COALESCE((
        SELECT CASE WHEN root.path = '/' THEN 1
                    ELSE length(root.path) - length(replace(root.path, '/', '')) + 1 END
        FROM folders root WHERE root.id = sqlc.narg('root_id') AND root.project_id = sqlc.arg('project_id')
    ), 0) AS base_depth
), folder_tree AS (
    SELECT f0.id, f0.project_id, f0.parent_id, f0.name, f0.path, f0.default_ttl_days,
           f0.created_at, f0.updated_at
    FROM folders f0
    WHERE f0.project_id = sqlc.arg('project_id') AND (sqlc.narg('root_id')::uuid IS NULL AND f0.parent_id IS NULL OR f0.parent_id = sqlc.narg('root_id')::uuid)
      AND f0.deleted_at IS NULL
    UNION ALL
    SELECT f.id, f.project_id, f.parent_id, f.name, f.path, f.default_ttl_days,
           f.created_at, f.updated_at
    FROM folders f
    JOIN folder_tree ft ON f.parent_id = ft.id
    CROSS JOIN root_info ri
    WHERE f.project_id = sqlc.arg('project_id')
      AND f.deleted_at IS NULL
      AND (CASE WHEN f.path = '/' THEN 1
                ELSE length(f.path) - length(replace(f.path, '/', '')) + 1 END) - ri.base_depth <= sqlc.arg('max_depth')::int
)
SELECT id, project_id, parent_id, name, path, default_ttl_days, created_at, updated_at
FROM folder_tree;

-- name: GetAncestorFolders :many
SELECT id, path FROM folders
WHERE project_id = sqlc.arg('project_id') AND path = ANY(sqlc.arg('paths')::text[]) AND deleted_at IS NULL
ORDER BY path;

-- name: GetAncestorFolderDetails :many
SELECT id, project_id, parent_id, name, path, default_ttl_days, created_by, created_at, updated_at, deleted_at, deleted_by
FROM folders
WHERE project_id = sqlc.arg('project_id') AND path = ANY(sqlc.arg('paths')::text[]) AND deleted_at IS NULL
ORDER BY path;

-- name: UpdateFolderPath :one
UPDATE folders
SET name = $2, path = $3, parent_id = $4, default_ttl_days = $5, updated_at = NOW()
WHERE id = $1 AND project_id = $6 AND deleted_at IS NULL
RETURNING updated_at;

-- name: GetFolderProject :one
-- Which project a folder belongs to. Used to re-establish scope after a row
-- lock that deliberately does not join, so the lock cannot be confused by
-- EvalPlanQual but the caller still refuses a resource from another project.
SELECT project_id FROM folders WHERE id = $1 AND deleted_at IS NULL;

-- name: GetFolderForRenameForUpdate :one
-- The folder's own row, locked, for a rename that must preserve everything
-- except the name: parent and retention come back as they are right now, not
-- as some caller loaded them before the transaction.
SELECT parent_id, path FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL
FOR UPDATE;

-- name: RenameFolderInPlace :one
-- Name and derived path only. parent_id and default_ttl_days are deliberately
-- absent: a rename must never relocate a folder or reset its retention, and
-- writing values read before the transaction did both.
UPDATE folders
SET name = $2, path = $3, updated_at = NOW()
WHERE id = $1 AND project_id = $4 AND deleted_at IS NULL
RETURNING updated_at;

-- name: UpdateDescendantFolderPaths :exec
-- trash-exempt: trashed descendants move with their parent so later restore paths remain valid.
UPDATE folders
SET path = sqlc.arg('new_path')::text || SUBSTRING(path FROM LENGTH(sqlc.arg('old_path')::text) + 1), updated_at = NOW()
WHERE project_id = sqlc.arg('project_id') AND path LIKE sqlc.arg('old_path_escaped')::text || '/%';
