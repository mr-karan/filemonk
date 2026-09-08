-- name: CreateIncompleteUpload :one
INSERT INTO incomplete_uploads (
    id, project_id, folder_id, filename, size_bytes, offset_bytes, mime_type,
    storage_key, multipart_upload_id, part_size, checksum_state, ttl_days, uploaded_by, staged, conflict_policy, replace_file_id, expected_revision_id
)
VALUES (
    sqlc.arg(id), sqlc.arg(project_id), sqlc.arg(folder_id), sqlc.arg(filename),
    sqlc.arg(size_bytes), sqlc.arg(offset_bytes), sqlc.arg(mime_type), sqlc.arg(storage_key),
    sqlc.arg(multipart_upload_id), sqlc.arg(part_size), sqlc.arg(checksum_state),
    sqlc.arg(ttl_days), sqlc.arg(uploaded_by), sqlc.arg(staged), sqlc.arg(conflict_policy), sqlc.narg(replace_file_id), sqlc.narg(expected_revision_id)
)
RETURNING created_at, updated_at;

-- name: GetIncompleteUploadByID :one
SELECT * FROM incomplete_uploads WHERE id = sqlc.arg(id);

-- name: AdvanceIncompleteUploadOffset :execrows
UPDATE incomplete_uploads
SET offset_bytes = sqlc.arg(new_offset), checksum_state = sqlc.arg(checksum_state)
WHERE id = sqlc.arg(id)
  AND offset_bytes = sqlc.arg(expected_offset)
  AND lease_token = sqlc.arg(lease_token);

-- name: ResetIncompleteUploadProgress :execrows
UPDATE incomplete_uploads
SET offset_bytes = 0, checksum_state = NULL
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token);

-- name: AcquireIncompleteUploadLease :execrows
UPDATE incomplete_uploads
SET lease_token = sqlc.arg(lease_token),
    lease_expires_at = NOW() + sqlc.arg(lease_ttl)::interval,
    cleanup_claimed_at = NULL
WHERE id = sqlc.arg(id)
  AND (lease_token IS NULL OR lease_expires_at IS NULL OR lease_expires_at < NOW());

-- name: IncompleteUploadExists :one
SELECT EXISTS (SELECT 1 FROM incomplete_uploads WHERE id = sqlc.arg(id));

-- name: ReleaseIncompleteUploadLease :exec
UPDATE incomplete_uploads
SET lease_token = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token);

-- name: BeginIncompleteUploadFinalizing :execrows
UPDATE incomplete_uploads
SET status = 'finalizing'
WHERE id = sqlc.arg(id)
  AND lease_token = sqlc.arg(lease_token)
  AND offset_bytes = sqlc.arg(expected_offset);

-- name: DeleteIncompleteUpload :execrows
DELETE FROM incomplete_uploads WHERE id = sqlc.arg(id);

-- name: ClaimExpiredUploads :many
WITH candidates AS (
    SELECT u.id
    FROM incomplete_uploads u
    WHERE (
        (u.updated_at < sqlc.arg(cutoff) AND u.cleanup_claimed_at IS NULL)
        OR u.cleanup_claimed_at < NOW() - sqlc.arg(lease_ttl)::interval
    )
    AND (u.lease_token IS NULL OR u.lease_expires_at IS NULL OR u.lease_expires_at < NOW())
    ORDER BY u.updated_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE SKIP LOCKED
)
UPDATE incomplete_uploads u
SET lease_token = sqlc.arg(lease_token),
    lease_expires_at = NOW() + sqlc.arg(lease_ttl)::interval,
    cleanup_claimed_at = NOW()
FROM candidates c, projects p
WHERE u.id = c.id AND p.id = u.project_id
RETURNING u.id, u.project_id, u.storage_key, u.multipart_upload_id, u.status,
          p.storage_backend;

-- name: DeleteClaimedUpload :execrows
DELETE FROM incomplete_uploads
WHERE id = sqlc.arg(id)
  AND lease_token = sqlc.arg(lease_token)
  AND cleanup_claimed_at IS NOT NULL;

-- name: UpsertUploadPart :exec
INSERT INTO upload_parts (upload_id, part_number, size_bytes, etag)
VALUES ($1, $2, $3, $4)
ON CONFLICT (upload_id, part_number)
DO UPDATE SET size_bytes = EXCLUDED.size_bytes, etag = EXCLUDED.etag;

-- name: ListUploadParts :many
SELECT upload_id, part_number, size_bytes, etag
FROM upload_parts
WHERE upload_id = $1
ORDER BY part_number ASC;
