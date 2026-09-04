-- Quota reads used by writes must lock the project row before calculating usage.
-- The team lateral join is intentionally repeated here rather than assembled
-- in Go, so sqlc owns the complete statement and its transaction semantics.

-- name: LockProjectQuota :one
SELECT CASE WHEN COALESCE(p.storage_quota_bytes, t.storage_quota_bytes) IS NULL
            THEN NULL::bigint
            ELSE COALESCE(p.storage_quota_bytes, t.storage_quota_bytes)
       END AS storage_quota_bytes
FROM projects p
LEFT JOIN LATERAL (
    SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes
    FROM groups g
    WHERE g.id = p.owner_group_id
       OR g.id IN (
           SELECT tpa.group_id FROM team_project_access tpa
           WHERE tpa.project_id = p.id
       )
) t ON TRUE
WHERE p.id = $1
FOR UPDATE OF p;

-- name: StorageUsedForProject :one
SELECT COALESCE(SUM(f.size_bytes), 0)::bigint
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1 AND f.deleted_at IS NULL;

-- name: GetFileForContentReplacement :one
SELECT f.size_bytes, f.storage_key, f.mime_type, f.checksum_sha256,
       f.folder_id, f.name, f.uploaded_by
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = $1 AND fo.project_id = $2 AND f.deleted_at IS NULL
FOR UPDATE OF f;

-- name: ArchiveReplacedFile :exec
INSERT INTO files (
    id, folder_id, name, size_bytes, mime_type, storage_key,
    checksum_sha256, metadata, uploaded_by, deleted_at, deleted_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), $10);

-- name: UpdateFileContent :execrows
UPDATE files
SET storage_key = $2, size_bytes = $3, mime_type = $4,
    checksum_sha256 = $5, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL;
