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

-- name: LockProjectStorageBackend :one
SELECT storage_backend FROM projects WHERE id = $1 FOR UPDATE;

-- name: ListProjectFileStorageKeys :many
SELECT f.storage_key
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE fo.project_id = $1;

-- name: ListProjectIncompleteUploads :many
SELECT storage_key, multipart_upload_id
FROM incomplete_uploads
WHERE project_id = $1;

-- name: CountAccessibleProjects :one
SELECT COUNT(*)
FROM projects p
WHERE p.owner_id = $1
   OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = p.id AND pm.user_id = $1)
   OR EXISTS (
     SELECT 1 FROM team_project_access tpa
     JOIN group_members gm ON gm.group_id = tpa.group_id
     WHERE tpa.project_id = p.id AND gm.user_id = $1
   );

-- name: ListAccessibleProjects :many
SELECT p.*
FROM projects p
WHERE p.owner_id = $1
   OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = p.id AND pm.user_id = $1)
   OR EXISTS (
     SELECT 1 FROM team_project_access tpa
     JOIN group_members gm ON gm.group_id = tpa.group_id
     WHERE tpa.project_id = p.id AND gm.user_id = $1
   )
ORDER BY p.name ASC, p.id ASC
LIMIT $2 OFFSET $3;

-- name: ListAccessibleProjectsWithRoles :many
SELECT sqlc.embed(p), selected.slug AS role, selected.display_name AS role_name
FROM projects p
JOIN LATERAL (
  SELECT role_id, rr.slug, rr.display_name
  FROM (
    SELECT rr.id AS role_id
    FROM rbac_roles rr
    WHERE p.owner_id = $1 AND rr.scope = 'project' AND rr.slug = 'admin'
    UNION ALL
    SELECT pm.role_id FROM project_members pm WHERE pm.project_id = p.id AND pm.user_id = $1
    UNION ALL
    SELECT tpa.role_id FROM team_project_access tpa
    JOIN group_members gm ON gm.group_id = tpa.group_id
    WHERE tpa.project_id = p.id AND gm.user_id = $1
  ) AS bindings
  JOIN rbac_roles rr ON rr.id = bindings.role_id
  ORDER BY rr.rank DESC, rr.display_name, rr.id
  LIMIT 1
) selected ON TRUE
WHERE p.owner_id = $1
   OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = p.id AND pm.user_id = $1)
   OR EXISTS (
     SELECT 1 FROM team_project_access tpa
     JOIN group_members gm ON gm.group_id = tpa.group_id
     WHERE tpa.project_id = p.id AND gm.user_id = $1
   )
ORDER BY p.name ASC, p.id ASC
LIMIT $2 OFFSET $3;

-- name: CountProjects :one
SELECT COUNT(*) FROM projects;

-- name: ListProjectsByName :many
SELECT * FROM projects ORDER BY name LIMIT $1 OFFSET $2;

-- name: GetProjectStorageUsed :one
SELECT COALESCE(SUM(usage.size_bytes), 0)::bigint AS storage_used
FROM files f
JOIN file_storage_usage usage ON usage.id = f.id
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1 AND f.deleted_at IS NULL;

-- name: GetProjectFileCount :one
SELECT COUNT(f.id)
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1 AND f.deleted_at IS NULL;

-- name: GetProjectStats :one
SELECT COUNT(f.id) AS file_count, COALESCE(SUM(usage.size_bytes), 0)::bigint AS storage_used
FROM folders fo
LEFT JOIN files f ON f.folder_id = fo.id AND f.deleted_at IS NULL
LEFT JOIN file_storage_usage usage ON usage.id = f.id
WHERE fo.project_id = $1 AND fo.deleted_at IS NULL;

-- name: ListProjectStats :many
SELECT fo.project_id, COUNT(f.id), COALESCE(SUM(usage.size_bytes), 0)::bigint AS storage_used
FROM folders fo
LEFT JOIN files f ON f.folder_id = fo.id AND f.deleted_at IS NULL
LEFT JOIN file_storage_usage usage ON usage.id = f.id
WHERE fo.project_id = ANY($1::uuid[]) AND fo.deleted_at IS NULL
GROUP BY fo.project_id;

-- name: ListProjectStorageBackendSummary :many
SELECT storage_backend, COUNT(*), MIN(slug)::text AS example
FROM projects
GROUP BY storage_backend;

-- name: ResolveProjectLimits :many
SELECT p.id,
       COALESCE(p.storage_quota_bytes, t.storage_quota_bytes, 0)::bigint AS storage_quota_bytes,
       COALESCE((p.storage_quota_bytes IS NOT NULL OR t.storage_quota_bytes IS NOT NULL), FALSE)::boolean AS has_storage_quota_bytes,
       COALESCE(t.max_file_size_bytes, 0)::bigint AS max_file_size_bytes,
       COALESCE(t.max_file_size_bytes IS NOT NULL, FALSE)::boolean AS has_max_file_size_bytes,
       COALESCE(t.default_ttl_days, 0)::integer AS default_ttl_days,
       COALESCE(t.default_ttl_days IS NOT NULL, FALSE)::boolean AS has_default_ttl_days
FROM projects p
LEFT JOIN LATERAL (
    SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
           MIN(g.max_file_size_bytes) AS max_file_size_bytes,
           MIN(g.default_ttl_days) AS default_ttl_days
    FROM groups g
    WHERE g.id = p.owner_group_id
       OR g.id IN (
           SELECT tpa.group_id FROM team_project_access tpa
           WHERE tpa.project_id = p.id
       )
) t ON TRUE
WHERE p.id = ANY($1::uuid[]);
