-- As in files.sql: every query describing the live tree carries
-- deleted_at IS NULL, and the ones that deliberately do not are marked.

-- name: CreateFolder :one
INSERT INTO folders (id, project_id, parent_id, name, path, default_ttl_days, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetFolderByID :one
SELECT * FROM folders WHERE id = $1 AND deleted_at IS NULL;

-- name: GetFolderByIDForProject :one
SELECT * FROM folders WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL;

-- name: GetFolderByPath :one
SELECT * FROM folders WHERE project_id = $1 AND path = $2 AND deleted_at IS NULL;
-- name: ListFoldersByParent :many
SELECT * FROM folders WHERE project_id = sqlc.arg(project_id) AND parent_id = sqlc.arg(parent_id) AND deleted_at IS NULL
ORDER BY name
LIMIT sqlc.narg(max_rows)::integer OFFSET sqlc.arg(skip_rows)::integer;

-- name: CountFolderEntries :one
SELECT (SELECT COUNT(*) FROM folders fo WHERE fo.project_id = sqlc.arg(project_id) AND fo.parent_id = sqlc.arg(folder_id)::uuid AND fo.deleted_at IS NULL)::bigint AS folders,
       (SELECT COUNT(*) FROM files f WHERE f.folder_id = sqlc.arg(folder_id)::uuid AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > NOW()))::bigint AS files;

-- name: ListFoldersByPath :many
SELECT * FROM folders
WHERE project_id = $1 AND deleted_at IS NULL
  AND path_within(path, sqlc.arg(root_path)::text) AND path <> sqlc.arg(root_path)
ORDER BY name
LIMIT sqlc.arg(max_rows)::integer;
-- name: GetRootFolder :one
SELECT * FROM folders WHERE project_id = $1 AND parent_id IS NULL AND name = '' AND deleted_at IS NULL;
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

-- name: LockProjectMutation :exec
-- trash-exempt: advisory lock does not read application rows.
SELECT pg_advisory_xact_lock(sqlc.arg(lock_namespace)::int, hashtext(sqlc.arg(project_key)::text));

-- name: ListRootFolders :many
SELECT * FROM folders
WHERE project_id = $1 AND parent_id IS NULL AND name != '' AND deleted_at IS NULL
ORDER BY name;

-- name: GetFolderTree :many
-- trash-exempt: The caller resolves the root. Its row supplies depth; recursive candidates are filtered before hydration.
WITH RECURSIVE root_info AS (
    SELECT COALESCE((
        SELECT CASE WHEN root.path = '/' THEN 1
                    ELSE length(root.path) - length(replace(root.path, '/', '')) + 1 END
        FROM folders root WHERE root.id = sqlc.narg('root_id') AND root.project_id = sqlc.arg('project_id')
    ), 0) AS base_depth
), folder_tree AS (
    SELECT f0.id
    FROM folders f0
    WHERE f0.project_id = sqlc.arg('project_id') AND (sqlc.narg('root_id')::uuid IS NULL AND f0.parent_id IS NULL OR f0.parent_id = sqlc.narg('root_id')::uuid)
      AND f0.deleted_at IS NULL
    UNION ALL
    SELECT f.id
    FROM folders f
    JOIN folder_tree ft ON f.parent_id = ft.id
    CROSS JOIN root_info ri
    WHERE f.project_id = sqlc.arg('project_id')
      AND f.deleted_at IS NULL
      AND (CASE WHEN f.path = '/' THEN 1
                ELSE length(f.path) - length(replace(f.path, '/', '')) + 1 END) - ri.base_depth <= sqlc.arg('max_depth')::int
)
SELECT f.* FROM folder_tree ft JOIN folders f ON f.id = ft.id
LIMIT sqlc.arg(max_rows)::integer;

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
SET name = $2, path = $3, parent_id = $4, default_ttl_days = $5
WHERE id = $1 AND project_id = $6 AND deleted_at IS NULL
RETURNING *;

-- name: GetFolderForMutationForUpdate :one
SELECT * FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL
FOR UPDATE;

-- name: UpdateDescendantFolderPaths :exec
-- trash-exempt: trashed descendants move with their parent so later restore paths remain valid.
WITH RECURSIVE descendants (id, path) AS (
    SELECT id, sqlc.arg('new_path')::text || '/' || name
    FROM folders
    WHERE parent_id = sqlc.arg('folder_id')::uuid
    UNION ALL
    SELECT f.id, d.path || '/' || f.name
    FROM folders f JOIN descendants d ON f.parent_id = d.id
)
UPDATE folders f
SET path = d.path, updated_at = NOW()
FROM descendants d
WHERE f.id = d.id;
