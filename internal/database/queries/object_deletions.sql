-- name: ObjectDeletionGraceSeconds :one
SELECT extract(epoch FROM object_deletion_grace())::bigint AS seconds;

-- name: EnqueueObjectDeletions :exec
INSERT INTO pending_object_deletions (storage_key, storage_backend, delete_after)
SELECT k, sqlc.arg(storage_backend),
       COALESCE(sqlc.narg(delete_after)::timestamptz, clock_timestamp() + object_deletion_grace())
FROM unnest(sqlc.arg(storage_keys)::text[]) AS k
ON CONFLICT (storage_backend, storage_key) DO NOTHING;

-- name: ListDueObjectDeletions :many
SELECT id, storage_key, storage_backend, attempts, delete_after
FROM pending_object_deletions
WHERE delete_after <= LEAST(NOW(), sqlc.arg('cutoff')::timestamptz)
  AND (delete_after, id) > (
      COALESCE(sqlc.narg('after_delete_after')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('after_id')::uuid, '00000000-0000-0000-0000-000000000000')
  )
ORDER BY delete_after, id
LIMIT sqlc.arg('batch_size')
FOR UPDATE SKIP LOCKED;

-- name: DeletePendingObjectDeletion :exec
DELETE FROM pending_object_deletions WHERE id = $1;

-- name: FailPendingObjectDeletion :exec
UPDATE pending_object_deletions
SET attempts = attempts + 1, last_error = $2, delete_after = $3
WHERE id = $1;

-- name: CountPendingObjectDeletions :one
SELECT COUNT(*) FROM pending_object_deletions;

-- name: ExtendObjectDeletion :execrows
WITH locked AS MATERIALIZED (
    SELECT pending.id, pending.delete_after, pending.attempts FROM pending_object_deletions AS pending
    WHERE pending.storage_backend = sqlc.arg(storage_backend) AND pending.storage_key = sqlc.arg(storage_key)
    FOR UPDATE
)
UPDATE pending_object_deletions AS d
SET delete_after = clock_timestamp() + object_deletion_grace()
FROM locked
WHERE d.id = locked.id AND locked.attempts = 0 AND locked.delete_after > clock_timestamp();

-- Check the deadline after locking the queue row. Once it is due the reaper
-- can have selected the object, even if its first attempt has yet to finish.
-- name: ClaimObjectForPublication :execrows
WITH locked AS MATERIALIZED (
    SELECT pending.id, pending.delete_after, pending.attempts FROM pending_object_deletions AS pending
    WHERE pending.storage_key = sqlc.arg(storage_key)
      AND pending.storage_backend = (SELECT p.storage_backend::text FROM projects AS p WHERE p.id = sqlc.arg(project_id))
    FOR UPDATE
)
DELETE FROM pending_object_deletions AS d
USING locked
WHERE d.id = locked.id AND locked.attempts = 0 AND locked.delete_after > clock_timestamp();
