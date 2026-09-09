-- name: UpsertJob :one
INSERT INTO background_jobs (id, description, schedule, enabled)
VALUES ($1, $2, $3, $4)
ON CONFLICT (id) DO UPDATE SET description = $2, schedule = $3, updated_at = NOW()
RETURNING *;

-- name: GetJob :one
SELECT * FROM background_jobs WHERE id = $1;

-- name: ListJobs :many
SELECT * FROM background_jobs ORDER BY id;
-- name: SetJobEnabled :exec
UPDATE background_jobs SET enabled = $2, updated_at = NOW() WHERE id = $1;
-- name: CreateJobRun :one
INSERT INTO job_runs (id, job_id, status, started_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: UpdateJobRun :exec
UPDATE job_runs
SET status = $2, finished_at = $3, duration_ms = $4, items_processed = $5, error = $6, log = $7
WHERE id = $1;

-- name: ListJobRuns :many
SELECT * FROM job_runs
WHERE job_id = $1
ORDER BY started_at DESC
LIMIT $2 OFFSET $3;

-- name: CountJobRuns :one
SELECT COUNT(*) FROM job_runs WHERE job_id = $1;
-- name: CleanupOldJobRuns :exec
DELETE FROM job_runs WHERE started_at < $1;

-- name: RecordJobSuccess :execrows
UPDATE background_jobs
SET status = 'idle', last_run_at = NOW(), last_success_at = NOW(), last_error = NULL,
    run_count = run_count + 1, next_run_at = sqlc.narg('next_run_at'), updated_at = NOW()
WHERE id = sqlc.arg('job_id') AND lease_owner = sqlc.arg('lease_owner');

-- name: RecordJobFailure :execrows
UPDATE background_jobs
SET status = 'idle', last_run_at = NOW(), last_error = sqlc.arg('last_error'),
    fail_count = fail_count + 1, next_run_at = sqlc.narg('next_run_at'), updated_at = NOW()
WHERE id = sqlc.arg('job_id') AND lease_owner = sqlc.arg('lease_owner');

-- name: AcquireJobLease :one
UPDATE background_jobs b
SET status = 'running',
    lease_owner = sqlc.arg('lease_owner'),
    lease_expires_at = NOW() + sqlc.arg('lease_ttl')::interval,
    updated_at = NOW()
FROM (
    SELECT b.id, b.status AS prev_status
    FROM background_jobs b
    WHERE b.id = sqlc.arg('job_id')
    FOR UPDATE
) prev
WHERE b.id = prev.id
  AND b.enabled = TRUE
  AND (b.lease_expires_at IS NULL OR b.lease_expires_at < NOW())
RETURNING prev.prev_status = 'running' AS was_stuck;

-- name: ReleaseJobLease :exec
UPDATE background_jobs
SET lease_owner = NULL, lease_expires_at = NULL
WHERE id = $1 AND lease_owner = $2;

-- name: RenewJobLease :execrows
UPDATE background_jobs
SET lease_expires_at = NOW() + sqlc.arg('lease_ttl')::interval, updated_at = NOW()
WHERE id = sqlc.arg('job_id') AND lease_owner = sqlc.arg('lease_owner');

-- name: ListFilesForMissingObjectReconciliation :many
WITH objects AS (
    SELECT f.id, f.id AS file_id, p.id AS project_id, f.name, f.storage_key, p.storage_backend, f.created_at
    FROM files f JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
    WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
    UNION ALL
    SELECT v.id, f.id, p.id, v.name, v.storage_key, p.storage_backend, v.created_at
    FROM file_revisions v JOIN files f ON f.id = v.file_id JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
    WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
)
SELECT f.id, f.file_id, f.project_id, f.name, f.storage_key, f.storage_backend, f.created_at
FROM objects f
LEFT JOIN reconciliation_cursors c ON c.name = sqlc.arg('cursor_name')
WHERE f.created_at < sqlc.arg('before')
  AND (c.last_created_at IS NULL OR (f.created_at, f.id) > (c.last_created_at, c.last_id))
ORDER BY f.created_at, f.id
LIMIT sqlc.arg('batch_size');

-- name: ListFilesForChecksumReconciliation :many
WITH objects AS (
    SELECT f.id, f.id AS file_id, p.id AS project_id, f.name, f.storage_key, p.storage_backend, f.checksum_sha256, f.size_bytes, f.created_at
    FROM files f JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
    WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
    UNION ALL
    SELECT v.id, f.id, p.id, v.name, v.storage_key, p.storage_backend, v.checksum_sha256, v.size_bytes, v.created_at
    FROM file_revisions v JOIN files f ON f.id = v.file_id JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
    WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
)
SELECT f.id, f.file_id, f.project_id, f.name, f.storage_key, f.storage_backend, f.checksum_sha256, f.created_at
FROM objects f
LEFT JOIN reconciliation_cursors c ON c.name = sqlc.arg('cursor_name')
WHERE f.created_at < sqlc.arg('before')
  AND f.checksum_sha256 <> ''
  AND f.size_bytes BETWEEN 1 AND sqlc.arg('max_size')
  AND (c.last_created_at IS NULL OR (f.created_at, f.id) > (c.last_created_at, c.last_id))
ORDER BY f.created_at, f.id
LIMIT sqlc.arg('batch_size');

-- name: SaveReconciliationCursor :exec
INSERT INTO reconciliation_cursors (name, last_created_at, last_id)
VALUES ($1, $2, $3)
ON CONFLICT (name) DO UPDATE
SET last_created_at = EXCLUDED.last_created_at,
    last_id = EXCLUDED.last_id,
    updated_at = NOW();

-- name: ResetReconciliationCursor :exec
INSERT INTO reconciliation_cursors (name, last_created_at, last_id)
VALUES ($1, NULL, NULL)
ON CONFLICT (name) DO UPDATE
SET last_created_at = NULL, last_id = NULL, updated_at = NOW();

-- name: CountStalledUploads :one
SELECT COUNT(*) FILTER (WHERE updated_at < sqlc.arg('stalled_before')) AS stalled,
       COUNT(*) FILTER (WHERE offset_bytes = size_bytes AND updated_at < sqlc.arg('finalizing_before')) AS finalizing
FROM incomplete_uploads;
