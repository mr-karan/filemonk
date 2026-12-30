-- name: CreateIncompleteUpload :one
INSERT INTO incomplete_uploads (
    id, project_id, folder_id, filename, size_bytes, offset_bytes, mime_type,
    storage_key, checksum_state, ttl_days, uploaded_by, conflict_policy, replace_file_id, expected_revision_id, quota_reserved_bytes
)
VALUES (
    sqlc.arg(id), sqlc.arg(project_id), sqlc.arg(folder_id), sqlc.arg(filename),
    sqlc.arg(size_bytes), sqlc.arg(offset_bytes), sqlc.arg(mime_type), sqlc.arg(storage_key),
    sqlc.arg(checksum_state), sqlc.arg(ttl_days), sqlc.arg(uploaded_by),
    sqlc.arg(conflict_policy), sqlc.narg(replace_file_id), sqlc.narg(expected_revision_id), sqlc.arg(quota_reserved_bytes)
)
RETURNING created_at, updated_at;

-- name: SetIncompleteUploadFolder :execrows
UPDATE incomplete_uploads SET folder_id = sqlc.arg(folder_id) WHERE id = sqlc.arg(id);

-- name: GetIncompleteUploadByID :one
SELECT * FROM incomplete_uploads WHERE id = sqlc.arg(id);

-- name: AcquireIncompleteUploadLease :execrows
UPDATE incomplete_uploads
SET lease_token = sqlc.arg(lease_token),
    lease_expires_at = NOW() + sqlc.arg(lease_ttl)::interval
WHERE id = sqlc.arg(id)
  AND (lease_token IS NULL OR lease_expires_at IS NULL OR lease_expires_at < NOW());

-- name: IncompleteUploadExists :one
SELECT EXISTS (SELECT 1 FROM incomplete_uploads WHERE id = sqlc.arg(id));

-- name: ReleaseIncompleteUploadLease :exec
UPDATE incomplete_uploads
SET lease_token = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token);

-- name: ReleaseIncompleteUploadReservation :exec
UPDATE incomplete_uploads SET quota_reserved_bytes = 0
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token);

-- name: DeleteIncompleteUpload :execrows
DELETE FROM incomplete_uploads WHERE id = sqlc.arg(id);

-- Deleting the row is the whole cleanup: blocks cascade and their trigger
-- queues the objects. Unleased sessions only, so an active writer is not
-- swept mid-chunk.
-- name: DeleteExpiredUploads :many
DELETE FROM incomplete_uploads
WHERE id IN (
    SELECT e.id FROM incomplete_uploads e
    WHERE e.updated_at < sqlc.arg(cutoff)
      AND (e.lease_token IS NULL OR e.lease_expires_at IS NULL OR e.lease_expires_at < NOW())
    ORDER BY e.updated_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE SKIP LOCKED
)
RETURNING id;

-- name: GetUploadReceipt :one
SELECT size_bytes, filename, file_id FROM upload_receipts
WHERE id = sqlc.arg(id) AND project_id = sqlc.arg(project_id) AND uploaded_by = sqlc.arg(uploaded_by)
  AND completed_at > NOW() - sqlc.arg(retention)::interval;

-- name: DeleteExpiredUploadReceipts :exec
DELETE FROM upload_receipts WHERE id IN (
    SELECT id FROM upload_receipts WHERE completed_at < NOW() - sqlc.arg(retention)::interval LIMIT 1000
);

-- name: RenewIncompleteUploadLease :execrows
UPDATE incomplete_uploads
SET lease_expires_at = NOW() + sqlc.arg(lease_ttl)::interval
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token) AND lease_expires_at > NOW();

-- name: GetCommittedUploadBlock :one
SELECT storage_key, block_offset, size_bytes FROM upload_blocks
WHERE upload_id = sqlc.arg(upload_id) AND block_offset = sqlc.arg(block_offset) AND committed;

-- name: RegisterUploadBlock :execrows
INSERT INTO upload_blocks (storage_key, upload_id, block_offset, size_bytes, storage_backend)
SELECT sqlc.arg(storage_key), id, sqlc.arg(block_offset), sqlc.arg(size_bytes), sqlc.arg(storage_backend)
FROM incomplete_uploads
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token) AND lease_expires_at > NOW();

-- name: LockUploadQuotaReservation :one
SELECT uploaded_by, size_bytes, replace_file_id, expected_revision_id, quota_reserved_bytes
FROM incomplete_uploads
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token) AND lease_expires_at > NOW()
FOR UPDATE;

-- name: UploadQuotaReservationExpired :one
SELECT updated_at <= statement_timestamp() - upload_quota_reservation_ttl()
FROM incomplete_uploads WHERE id = $1;

-- name: AdvanceStagedUploadOffset :execrows
UPDATE incomplete_uploads
SET offset_bytes = sqlc.arg(new_offset), checksum_state = sqlc.arg(checksum_state)
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token)
  AND offset_bytes = sqlc.arg(expected_offset) AND lease_expires_at > NOW();

-- name: DeleteSupersededUploadBlocks :exec
DELETE FROM upload_blocks
WHERE upload_id = sqlc.arg(upload_id) AND block_offset = sqlc.arg(block_offset) AND storage_key <> sqlc.arg(storage_key);

-- name: CommitUploadBlock :execrows
UPDATE upload_blocks SET committed = TRUE WHERE upload_id = sqlc.arg(upload_id) AND storage_key = sqlc.arg(storage_key);

-- name: IsEntryNameTaken :one
SELECT (EXISTS(SELECT 1 FROM files f WHERE f.folder_id = sqlc.arg(folder_id) AND f.name = sqlc.arg(entry_name) AND f.deleted_at IS NULL)
     OR EXISTS(SELECT 1 FROM folders fo WHERE fo.parent_id = sqlc.arg(folder_id) AND fo.name = sqlc.arg(entry_name) AND fo.deleted_at IS NULL))::boolean;

-- name: ListEntryNamesLike :many
SELECT f.name FROM files f WHERE f.folder_id = sqlc.arg(folder_id) AND f.deleted_at IS NULL AND f.name LIKE sqlc.arg(pattern)::text ESCAPE '\'
UNION
SELECT fo.name FROM folders fo WHERE fo.parent_id = sqlc.arg(folder_id) AND fo.deleted_at IS NULL AND fo.name LIKE sqlc.arg(pattern)::text ESCAPE '\';
