-- name: LockCompletedUploadForPublication :one
SELECT conflict_policy, replace_file_id, expected_revision_id
FROM incomplete_uploads
WHERE id = sqlc.arg(id) AND lease_token = sqlc.arg(lease_token)
  AND lease_expires_at > NOW() AND offset_bytes = size_bytes
FOR UPDATE;

-- name: RecordUploadReceipt :exec
INSERT INTO upload_receipts (id, project_id, uploaded_by, size_bytes, filename, file_id)
VALUES (sqlc.arg(id), sqlc.arg(project_id), sqlc.arg(uploaded_by), sqlc.arg(size_bytes), sqlc.arg(filename), sqlc.arg(file_id));

-- name: LockCurrentFileRevision :one
SELECT f.revision_id, f.name, f.folder_id
FROM files f JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = sqlc.arg(id) AND fo.project_id = sqlc.arg(project_id)
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
FOR UPDATE OF f;

-- name: RetainCurrentFileRevision :exec
-- trash-exempt: The caller has locked the live file and keeps that lock through archival.
INSERT INTO file_revisions (id, file_id, project_id, revision_number, name, storage_key, storage_backend, size_bytes, mime_type, checksum_sha256, uploaded_by, created_at)
SELECT f.revision_id, f.id, p.id, f.revision_number, f.name, f.storage_key, p.storage_backend,
       f.size_bytes, f.mime_type, f.checksum_sha256, f.uploaded_by, f.content_created_at
FROM files f JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
WHERE f.id = sqlc.arg(id);

-- name: PublishFileRevision :one
-- trash-exempt: The caller updates the live file it already locked.
UPDATE files SET storage_key = sqlc.arg(storage_key), size_bytes = sqlc.arg(size_bytes),
    mime_type = sqlc.arg(mime_type), checksum_sha256 = sqlc.arg(checksum_sha256), uploaded_by = sqlc.arg(uploaded_by),
    revision_id = sqlc.arg(revision_id), revision_number = revision_number + 1,
    expires_at = LEAST(expires_at, sqlc.narg(expiry_limit)::timestamptz),
    content_created_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE id = sqlc.arg(id)
RETURNING revision_number, content_created_at, expires_at;

-- name: PruneFileRevisions :exec
DELETE FROM file_revisions WHERE id IN (
    SELECT v.id FROM file_revisions v WHERE v.file_id = sqlc.arg(file_id) ORDER BY v.revision_number DESC
    OFFSET sqlc.arg(retained)::bigint
);

-- name: TrashRevisionMoveSource :execrows
UPDATE files f SET deleted_at = statement_timestamp(), deleted_by = sqlc.arg(deleted_by), updated_at = statement_timestamp()
FROM folders fo
WHERE f.id = sqlc.arg(id) AND f.revision_id = sqlc.arg(revision_id) AND f.folder_id = sqlc.arg(folder_id)
  AND f.name = sqlc.arg(name) AND fo.id = f.folder_id AND fo.project_id = sqlc.arg(project_id)
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > statement_timestamp());

-- name: RecordFileRevisionCreation :exec
-- trash-exempt: The caller logs the file it published in the same transaction.
INSERT INTO audit_logs (id, project_id, project_label, user_id, actor_label, action, resource_type, resource_id, ip_address, user_agent, metadata)
SELECT sqlc.arg(id), p.id, p.name, u.id, u.email, sqlc.arg(action), 'file', f.id,
       sqlc.narg(ip_address), sqlc.narg(user_agent),
       jsonb_strip_nulls(jsonb_build_object(
           'actor_name', u.name, 'name', f.name, 'path', rtrim(fo.path, '/') || '/' || f.name, 'size_bytes', f.size_bytes,
           'revision_id', f.revision_id, 'revision_number', f.revision_number, 'replaced', true,
           'previous_revision_id', sqlc.arg(previous_revision_id)::uuid, 'via', sqlc.narg(via)::text
       ))
FROM files f JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id JOIN users u ON u.id = f.uploaded_by
WHERE f.id = sqlc.arg(file_id);

-- name: ListFileRevisions :many
SELECT v.id, v.file_id, v.revision_number, v.name, v.size_bytes, v.mime_type,
       v.checksum_sha256, v.uploaded_by, u.name AS uploader_name, v.created_at, FALSE AS is_current
FROM file_revisions v JOIN files f ON f.id = v.file_id JOIN folders fo ON fo.id = f.folder_id JOIN users u ON u.id = v.uploaded_by
WHERE f.id = sqlc.arg(file_id) AND fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
UNION ALL
SELECT f.revision_id, f.id, f.revision_number, f.name, f.size_bytes, f.mime_type,
       f.checksum_sha256, f.uploaded_by, u.name, f.content_created_at, TRUE
FROM files f JOIN folders fo ON fo.id = f.folder_id JOIN users u ON u.id = f.uploaded_by
WHERE f.id = sqlc.arg(file_id) AND fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
ORDER BY revision_number DESC;

-- name: GetFileRevisionObject :one
SELECT v.storage_key, v.name, v.size_bytes, v.mime_type, v.checksum_sha256, v.created_at,
       f.name AS current_name, fo.path AS folder_path, f.folder_id
FROM file_revisions v JOIN files f ON f.id = v.file_id JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = sqlc.arg(file_id) AND v.id = sqlc.arg(revision_id) AND fo.project_id = sqlc.arg(project_id)
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > NOW())
UNION ALL
SELECT f.storage_key, f.name, f.size_bytes, f.mime_type, f.checksum_sha256, f.content_created_at,
       f.name, fo.path, f.folder_id
FROM files f JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = sqlc.arg(file_id) AND f.revision_id = sqlc.arg(revision_id) AND fo.project_id = sqlc.arg(project_id)
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > NOW());
