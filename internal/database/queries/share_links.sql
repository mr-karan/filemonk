-- name: IncrementDownloadCount :exec
UPDATE share_links SET download_count = download_count + 1 WHERE id = $1;

-- name: CreateShareLink :one
INSERT INTO share_links (
    id, token, resource_type, resource_id, password_hash, expires_at,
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
SELECT * FROM share_links WHERE token = $1;

-- name: ListActiveShareLinksByProject :many
SELECT * FROM share_links
WHERE is_active = TRUE AND project_id = $1
ORDER BY created_at DESC;

-- name: RevokeShareLink :one
UPDATE share_links SET is_active = FALSE WHERE token = $1 RETURNING id;

-- name: TryIncrementShareLinkDownloadCount :one
UPDATE share_links
SET download_count = download_count + 1
WHERE id = $1
  AND (max_downloads IS NULL OR download_count < max_downloads)
RETURNING id;
