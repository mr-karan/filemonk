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
  AND (NOT sqlc.arg(require_payload)::boolean OR b.pending_payload IS NOT NULL)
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

-- name: GetReconciliationCursor :one
SELECT last_created_at, last_id
FROM reconciliation_cursors
WHERE name = $1;

-- name: GetRecentReconciliationFindings :one
SELECT last_cycle_findings
FROM reconciliation_cursors
WHERE name = sqlc.arg('name') AND last_created_at IS NULL AND updated_at > sqlc.arg('since');

-- name: ListFilesForMissingObjectReconciliation :many
(
SELECT f.id, f.id AS file_id, p.id AS project_id, f.storage_key, p.storage_backend, f.content_created_at AS created_at
FROM files f
JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND f.content_created_at < sqlc.arg('before')
  AND (f.content_created_at, f.id) > (
      COALESCE(sqlc.narg('last_created_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('last_id')::uuid, '00000000-0000-0000-0000-000000000000')
  )
ORDER BY f.content_created_at, f.id
LIMIT sqlc.arg('batch_size')
)
UNION ALL
(
SELECT v.id, f.id AS file_id, p.id AS project_id, v.storage_key, p.storage_backend, v.created_at AS created_at
FROM file_revisions v JOIN files f ON f.id = v.file_id
JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND v.created_at < sqlc.arg('before')
  AND (v.created_at, v.id) > (
      COALESCE(sqlc.narg('last_created_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('last_id')::uuid, '00000000-0000-0000-0000-000000000000')
  )
ORDER BY v.created_at, v.id
LIMIT sqlc.arg('batch_size')
)
ORDER BY created_at, id
LIMIT sqlc.arg('batch_size');

-- name: ListFilesForChecksumReconciliation :many
(
SELECT f.id, f.id AS file_id, p.id AS project_id, f.storage_key, p.storage_backend, f.checksum_sha256, f.content_created_at AS created_at
FROM files f
JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND f.content_created_at < sqlc.arg('before')
  AND (f.content_created_at, f.id) > (
      COALESCE(sqlc.narg('last_created_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('last_id')::uuid, '00000000-0000-0000-0000-000000000000')
  )
  AND f.checksum_sha256 <> ''
  AND f.size_bytes BETWEEN 1 AND sqlc.arg('max_size')
ORDER BY f.content_created_at, f.id
LIMIT sqlc.arg('batch_size')
)
UNION ALL
(
SELECT v.id, f.id AS file_id, p.id AS project_id, v.storage_key, p.storage_backend, v.checksum_sha256, v.created_at AS created_at
FROM file_revisions v JOIN files f ON f.id = v.file_id
JOIN folders fo ON fo.id = f.folder_id JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND v.created_at < sqlc.arg('before')
  AND (v.created_at, v.id) > (
      COALESCE(sqlc.narg('last_created_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('last_id')::uuid, '00000000-0000-0000-0000-000000000000')
  )
  AND v.checksum_sha256 <> ''
  AND v.size_bytes BETWEEN 1 AND sqlc.arg('max_size')
ORDER BY v.created_at, v.id
LIMIT sqlc.arg('batch_size')
)
ORDER BY created_at, id
LIMIT sqlc.arg('batch_size');

-- name: SaveReconciliationCursor :one
-- A pass that could not read every object keeps updated_at at -infinity, so it
-- never counts as a recent pass.
INSERT INTO reconciliation_cursors (name, last_created_at, last_id, cycle_findings, last_cycle_findings, updated_at)
VALUES (sqlc.arg('name'), sqlc.narg('last_created_at'), sqlc.narg('last_id'),
        CASE WHEN sqlc.narg('last_created_at')::timestamptz IS NULL THEN 0 ELSE sqlc.arg('findings')::bigint END,
        CASE WHEN sqlc.narg('last_created_at')::timestamptz IS NULL THEN sqlc.arg('findings')::bigint ELSE 0 END,
        CASE WHEN sqlc.arg('has_unread')::boolean THEN '-infinity'::timestamptz ELSE NOW() END)
ON CONFLICT (name) DO UPDATE
SET last_created_at = EXCLUDED.last_created_at,
    last_id = EXCLUDED.last_id,
    cycle_findings = CASE WHEN EXCLUDED.last_created_at IS NULL THEN 0
                          ELSE reconciliation_cursors.cycle_findings + EXCLUDED.cycle_findings END,
    last_cycle_findings = CASE WHEN EXCLUDED.last_created_at IS NULL
                               THEN reconciliation_cursors.cycle_findings + EXCLUDED.last_cycle_findings
                               ELSE reconciliation_cursors.last_cycle_findings END,
    updated_at = CASE WHEN reconciliation_cursors.last_created_at IS NOT NULL AND reconciliation_cursors.updated_at = '-infinity'
                      THEN '-infinity' ELSE EXCLUDED.updated_at END
RETURNING greatest(cycle_findings, last_cycle_findings)::bigint;

-- name: ListUnknownObjectKeys :many
-- trash-exempt: The object of an item in the trash is not unknown.
SELECT k::text AS storage_key
FROM unnest(sqlc.arg(storage_keys)::text[]) AS k
WHERE NOT EXISTS (SELECT 1 FROM files f WHERE f.storage_key = k)
  AND NOT EXISTS (SELECT 1 FROM file_revisions v WHERE v.storage_key = k)
  AND NOT EXISTS (SELECT 1 FROM incomplete_uploads i WHERE i.storage_key = k)
  AND NOT EXISTS (SELECT 1 FROM upload_blocks b WHERE b.storage_key = k)
  AND NOT EXISTS (SELECT 1 FROM pending_object_deletions d
                  WHERE d.storage_backend = sqlc.arg(storage_backend) AND d.storage_key = k);

-- name: CountStalledUploads :one
SELECT COUNT(*) FILTER (WHERE updated_at < sqlc.arg('stalled_before')) AS stalled,
       COUNT(*) FILTER (WHERE offset_bytes = size_bytes AND updated_at < sqlc.arg('finalizing_before')) AS finalizing
FROM incomplete_uploads;
