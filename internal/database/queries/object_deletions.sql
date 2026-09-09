-- name: EnqueueObjectDeletions :exec
INSERT INTO pending_object_deletions (storage_key, storage_backend, delete_after)
SELECT k, $2, $3 FROM unnest($1::text[]) AS k
ON CONFLICT (storage_backend, storage_key) DO NOTHING;

-- name: ListDueObjectDeletions :many
SELECT id, storage_key, storage_backend, attempts
FROM pending_object_deletions
WHERE delete_after <= NOW()
ORDER BY delete_after
LIMIT $1;

-- name: DeletePendingObjectDeletion :exec
DELETE FROM pending_object_deletions WHERE id = $1;

-- name: FailPendingObjectDeletion :exec
UPDATE pending_object_deletions
SET attempts = attempts + 1, last_error = $2, delete_after = $3
WHERE id = $1;

-- name: CountPendingObjectDeletions :one
SELECT COUNT(*) FROM pending_object_deletions;

-- name: ExtendObjectDeletion :exec
UPDATE pending_object_deletions
SET delete_after = sqlc.arg(delete_after)
WHERE storage_key = sqlc.arg(storage_key) AND attempts = 0 AND delete_after > NOW();
