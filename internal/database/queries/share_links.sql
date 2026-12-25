-- name: CreateShareLink :one
INSERT INTO share_links (
    id, token_hash, resource_type, resource_id, password_hash, expires_at,
    max_downloads, created_by, allow_upload, project_id
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, (
    SELECT fo.project_id
    FROM folders fo
    WHERE $3 = 'folder'::resource_type AND fo.id = $4 AND fo.deleted_at IS NULL
    UNION ALL
    SELECT fo.project_id
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id
    WHERE $3 = 'file'::resource_type AND f.id = $4
      AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
    LIMIT 1
))
RETURNING *;

-- name: GetShareLinkByToken :one
SELECT sl.* FROM share_links sl WHERE token_hash = $1
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = sl.project_id AND NOT s.available);

-- name: GetShareLinkInProject :one
SELECT * FROM share_links WHERE id = $1 AND project_id = $2;

-- name: ListActiveShareLinksByProject :many
SELECT * FROM share_links
WHERE is_active = TRUE AND project_id = sqlc.arg('project_id')
  AND (sqlc.narg('resource_type')::resource_type IS NULL OR resource_type = sqlc.narg('resource_type'))
  AND (sqlc.narg('resource_id')::uuid IS NULL OR resource_id = sqlc.narg('resource_id'))
ORDER BY created_at DESC;

-- name: RevokeShareLink :one
UPDATE share_links SET is_active = FALSE WHERE id = $1 RETURNING id;

-- name: TryIncrementShareLinkDownloadCount :one
UPDATE share_links
SET download_count = download_count + 1
WHERE id = $1
  AND is_active = TRUE
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = share_links.project_id AND NOT s.available)
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
  AND (max_downloads IS NULL OR download_count < max_downloads)
RETURNING id;
