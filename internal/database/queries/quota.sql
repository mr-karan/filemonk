-- name: LockProjectQuota :one
SELECT COALESCE(l.storage_quota_bytes, 0)::bigint AS storage_quota_bytes,
       (l.storage_quota_bytes IS NOT NULL)::boolean AS has_storage_quota_bytes
FROM projects p
CROSS JOIN LATERAL project_limits(p.id) l
WHERE p.id = sqlc.arg(project_id)
FOR UPDATE OF p;

-- Retained versions of live files count toward quota.
-- name: StorageUsedForProject :one
SELECT project_storage_used(sqlc.arg(project_id)::uuid)::bigint AS storage_used;
