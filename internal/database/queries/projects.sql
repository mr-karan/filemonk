-- name: CreateProject :one
INSERT INTO projects (id, name, slug, description, owner_id, storage_backend, storage_quota_bytes, owner_group_id, created_by_user_id, default_ttl_days)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetProjectByID :one
SELECT * FROM projects WHERE id = $1;

-- name: GetProjectBySlug :one
SELECT * FROM projects WHERE slug = $1;

-- name: LockProject :one
-- UpdateProject takes the same lock.
SELECT * FROM projects WHERE id = $1 FOR NO KEY UPDATE;

-- name: UpdateProject :one
UPDATE projects
SET name = COALESCE(sqlc.narg(name), name), description = COALESCE(sqlc.narg(description), description), updated_at = NOW(),
    storage_quota_bytes = CASE WHEN sqlc.arg(set_storage_quota)::boolean THEN sqlc.narg(storage_quota_bytes) ELSE storage_quota_bytes END,
    owner_group_id = CASE WHEN sqlc.arg(set_owner_group)::boolean THEN sqlc.narg(owner_group_id) ELSE owner_group_id END,
    default_ttl_days = CASE WHEN sqlc.arg(set_default_ttl)::boolean THEN sqlc.narg(default_ttl_days) ELSE default_ttl_days END
WHERE id = sqlc.arg(id) AND personal_owner_id IS NULL
RETURNING *;

-- name: DeleteProject :execrows
DELETE FROM projects WHERE id = $1 AND personal_owner_id IS NULL;

-- name: LockProjectStorageBackend :one
SELECT storage_backend FROM projects WHERE id = $1 FOR UPDATE;

-- name: GetProjectStorageBackend :one
SELECT storage_backend FROM projects WHERE id = $1;

-- name: ListProjectFileStorageKeys :many
-- trash-exempt: Project deletion collects the objects from live files and trash before cascading.
SELECT f.storage_key
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE fo.project_id = $1;

-- name: CountAccessibleProjects :one
SELECT COUNT(*)
FROM projects p
WHERE EXISTS (
    SELECT 1 FROM user_project_bindings b WHERE b.project_id = p.id AND b.user_id = sqlc.arg(user_id)
);

-- name: ListAccessibleProjects :many
SELECT p.*
FROM projects p
WHERE EXISTS (
    SELECT 1 FROM user_project_bindings b WHERE b.project_id = p.id AND b.user_id = sqlc.arg(user_id)
)
ORDER BY p.name ASC, p.id ASC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAccessibleProjectsWithRoles :many
SELECT sqlc.embed(p), selected.slug AS role, selected.display_name AS role_name
FROM projects p
JOIN LATERAL (
    SELECT rr.slug, rr.display_name
    FROM user_project_bindings b
    JOIN rbac_roles rr ON rr.id = b.role_id
    WHERE b.project_id = p.id AND b.user_id = sqlc.arg(user_id)
    ORDER BY rr.rank DESC, rr.display_name, rr.id
    LIMIT 1
) selected ON TRUE
ORDER BY p.name ASC, p.id ASC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountProjects :one
SELECT COUNT(*) FROM projects
WHERE personal_owner_id IS NULL OR (personal_owner_id = sqlc.narg(personal_owner)::uuid AND personal_retired_at IS NULL);

-- name: ListProjectsByName :many
SELECT * FROM projects
WHERE personal_owner_id IS NULL OR (personal_owner_id = sqlc.narg(personal_owner)::uuid AND personal_retired_at IS NULL)
ORDER BY name, id LIMIT $1 OFFSET $2;

-- name: GetProjectStats :one
SELECT COUNT(f.id) AS file_count, project_storage_used(sqlc.arg(project_id)::uuid)::bigint AS storage_used
FROM folders fo
LEFT JOIN files f ON f.folder_id = fo.id AND f.deleted_at IS NULL
WHERE fo.project_id = sqlc.arg(project_id) AND fo.deleted_at IS NULL;

-- name: ListProjectStats :many
SELECT fo.project_id, COUNT(f.id), project_storage_used(fo.project_id)::bigint AS storage_used
FROM folders fo
LEFT JOIN files f ON f.folder_id = fo.id AND f.deleted_at IS NULL
WHERE fo.project_id = ANY(sqlc.arg(project_ids)::uuid[]) AND fo.deleted_at IS NULL
GROUP BY fo.project_id;

-- name: ListProjectStorageBackendSummary :many
SELECT storage_backend, COUNT(*), MIN(slug)::text AS example
FROM projects
GROUP BY storage_backend;

-- name: ResolveProjectLimits :many
SELECT p.id, (p.personal_owner_id IS NOT NULL)::boolean AS is_personal,
       COALESCE(l.storage_quota_bytes, 0)::bigint AS storage_quota_bytes,
       (l.storage_quota_bytes IS NOT NULL)::boolean AS has_storage_quota_bytes,
       (p.personal_owner_id IS NULL AND p.storage_quota_bytes IS NULL AND EXISTS (
           SELECT 1 FROM groups g WHERE g.storage_quota_bytes IS NOT NULL
             AND (g.id = p.owner_group_id OR EXISTS (
                 SELECT 1 FROM team_project_access tpa WHERE tpa.project_id = p.id AND tpa.group_id = g.id
             ))
       ))::boolean AS quota_from_team,
       COALESCE(l.max_file_size_bytes, 0)::bigint AS max_file_size_bytes,
       (l.max_file_size_bytes IS NOT NULL)::boolean AS has_max_file_size_bytes,
       COALESCE(l.default_ttl_days, 0)::integer AS default_ttl_days,
       (l.default_ttl_days IS NOT NULL)::boolean AS has_default_ttl_days
FROM projects p
CROSS JOIN LATERAL project_limits(p.id) l
WHERE p.id = ANY(sqlc.arg(project_ids)::uuid[]);
