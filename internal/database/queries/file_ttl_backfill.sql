-- name: FileTTLBackfillSchedule :one
SELECT now()::timestamptz AS cutoff,
       (now() + sqlc.arg(cap_days)::int * interval '24 hours')::timestamptz AS deadline;

-- name: PreviewFileTTLBackfill :many
SELECT p.id AS project_id, p.name AS project_name, count(*) AS file_count, sum(f.size_bytes)::bigint AS size_bytes
FROM files f
JOIN folders fo ON fo.id = f.folder_id
JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id AND s.frozen)
  AND (f.expires_at IS NULL OR f.expires_at > sqlc.arg(deadline)::timestamptz)
GROUP BY p.id, p.name
ORDER BY p.name, p.id;

-- name: ApplyFileTTLBackfillBatch :many
WITH candidates AS (
    SELECT f.id
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id
    WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id AND s.frozen)
      AND f.id > sqlc.arg(after_id)::uuid
      AND (f.expires_at IS NULL
           OR (f.created_at <= sqlc.arg(cutoff)::timestamptz
               AND f.expires_at > sqlc.arg(deadline)::timestamptz))
    ORDER BY f.id
    LIMIT sqlc.arg(batch_size)
    FOR UPDATE OF f
), changed AS (
    UPDATE files f
    SET expires_at = sqlc.arg(deadline)::timestamptz, updated_at = statement_timestamp()
    FROM candidates c
    WHERE f.id = c.id AND f.deleted_at IS NULL
    RETURNING f.id
)
SELECT id FROM changed ORDER BY id;

-- name: LockJobPayload :one
SELECT pending_payload FROM background_jobs WHERE id = $1 FOR UPDATE;

-- name: QueueJobPayload :execrows
UPDATE background_jobs SET pending_payload = $2, updated_at = NOW()
WHERE id = $1 AND enabled AND pending_payload IS NULL;

-- name: SetJobPayload :exec
UPDATE background_jobs SET pending_payload = $2, updated_at = NOW() WHERE id = $1;

-- name: LockBackfillAuditUser :one
SELECT id FROM users WHERE id = $1 FOR KEY SHARE;
