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
