-- name: ProjectQuota :one
-- An instance that has never saved the version setting uses the default, 10.
SELECT COALESCE(l.storage_quota_bytes, 0)::bigint AS storage_quota_bytes,
       COALESCE((SELECT value::integer FROM settings WHERE key = 'file_version_limit'), 10)::integer AS file_version_limit
FROM project_limits(sqlc.arg(project_id)::uuid) l;

-- Retained versions of live files count toward quota.
-- name: StorageUsedForProject :one
SELECT project_storage_used(sqlc.arg(project_id)::uuid)::bigint AS storage_used;

-- The rules for a reservation that counts are those of user_storage_reserved.
-- quota_reserved_bytes is what the uploader is charged. A replacement adds less
-- to the project when it prunes versions that other people uploaded. A pending
-- object does not say what it replaces, so its charge is an upper bound.
-- name: ProjectStorageCommittedAndReserved :one
SELECT (project_storage_used(sqlc.arg(project_id)::uuid)
    + COALESCE((SELECT SUM(d.quota_reserved_bytes) FROM pending_object_deletions d
                WHERE starts_with(d.storage_key, sqlc.arg(project_id)::uuid::text || '/') AND d.quota_reserved_bytes > 0
                  AND d.delete_after > statement_timestamp() AND d.attempts = 0
                  AND d.storage_key IS DISTINCT FROM sqlc.narg(object_key)::text), 0)
    + COALESCE((SELECT SUM(GREATEST(i.size_bytes - pruned.size_bytes, 0)) FROM incomplete_uploads i
                CROSS JOIN LATERAL (
                    SELECT COALESCE(SUM(old.size_bytes), 0) AS size_bytes FROM (
                        SELECT v.size_bytes FROM file_revision_storage v
                        WHERE v.file_id = i.replace_file_id
                        ORDER BY v.revision_number DESC OFFSET GREATEST(sqlc.arg(version_limit)::integer - 1, 0)
                    ) old
                ) pruned
                WHERE i.project_id = sqlc.arg(project_id)::uuid AND i.quota_reserved_bytes > 0
                  AND i.updated_at > statement_timestamp() - upload_quota_reservation_ttl()
                  AND i.id IS DISTINCT FROM sqlc.narg(upload_id)::uuid
                  AND (i.replace_file_id IS NULL OR EXISTS (
                      SELECT 1 FROM files f WHERE f.id = i.replace_file_id AND f.deleted_at IS NULL
                        AND f.revision_id = i.expected_revision_id
                  ))), 0)
)::bigint AS storage_used;

-- name: LockUserStorageQuotas :exec
SELECT lock_user_storage_quotas(sqlc.arg(user_ids)::uuid[]);

-- name: UserStorageQuota :one
SELECT user_storage_quota(sqlc.arg(user_id)::uuid)::bigint AS storage_quota_bytes;

-- name: UserStorageStats :many
SELECT u.id, (user_storage_used(u.id) + user_storage_reserved(u.id, NULL, NULL))::bigint AS storage_used,
       user_storage_quota(u.id)::bigint AS effective_storage_quota_bytes
FROM users u WHERE u.id = ANY(sqlc.arg(user_ids)::uuid[]);

-- name: UserStorageCommittedAndReserved :one
SELECT (user_storage_used(sqlc.arg(user_id)::uuid) + user_storage_reserved(
    sqlc.arg(user_id)::uuid, sqlc.narg(object_key)::text, sqlc.narg(upload_id)::uuid
))::bigint AS storage_used;

-- name: RevisionQuotaReservation :one
SELECT COALESCE(SUM(pruned.size_bytes), 0)::bigint AS project_credit,
       COALESCE(SUM(pruned.size_bytes) FILTER (WHERE pruned.uploaded_by = sqlc.arg(user_id)::uuid), 0)::bigint AS user_credit
FROM files f JOIN folders fo ON fo.id = f.folder_id
LEFT JOIN LATERAL (
    SELECT v.size_bytes, v.uploaded_by FROM file_revision_storage v
    WHERE v.file_id = f.id
    ORDER BY v.revision_number DESC OFFSET GREATEST(sqlc.arg(version_limit)::integer - 1, 0)
) pruned ON TRUE
WHERE f.id = sqlc.arg(file_id) AND fo.project_id = sqlc.arg(project_id)
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND f.revision_id = sqlc.arg(expected_revision_id)
GROUP BY f.id;

-- name: ReserveObjectWrite :exec
INSERT INTO pending_object_deletions (storage_key, storage_backend, delete_after, quota_user_id, quota_reserved_bytes)
VALUES (sqlc.arg(storage_key), sqlc.arg(storage_backend), clock_timestamp() + object_deletion_grace(),
        sqlc.narg(quota_user_id), sqlc.arg(quota_reserved_bytes));

-- name: ReleaseObjectWriteReservation :exec
UPDATE pending_object_deletions SET quota_user_id = NULL, quota_reserved_bytes = 0
WHERE storage_backend = sqlc.arg(storage_backend) AND storage_key = sqlc.arg(storage_key) AND quota_user_id IS NOT NULL;

-- name: EntryRemovalQuotaCredit :one
WITH RECURSIVE subtree AS (
    SELECT fo.id FROM folders fo
    WHERE fo.id = sqlc.arg(entry_id) AND fo.project_id = sqlc.arg(project_id) AND fo.deleted_at IS NULL
    UNION ALL
    SELECT fo.id FROM folders fo JOIN subtree s ON fo.parent_id = s.id
    WHERE fo.deleted_at IS NULL
)
SELECT COALESCE(SUM(v.size_bytes), 0)::bigint AS project_credit,
       COALESCE(SUM(v.size_bytes) FILTER (WHERE v.uploaded_by = sqlc.arg(user_id)::uuid), 0)::bigint AS user_credit
FROM files f JOIN folders fo ON fo.id = f.folder_id
JOIN file_revision_storage v ON v.file_id = f.id
WHERE fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL
  AND (f.id = sqlc.arg(entry_id) OR f.folder_id IN (SELECT id FROM subtree));
