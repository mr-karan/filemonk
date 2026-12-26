-- name: ListSettings :many
SELECT key, value FROM settings;

-- name: LockSettings :many
SELECT key, value FROM settings ORDER BY key FOR UPDATE;

-- name: UpsertSetting :exec
INSERT INTO settings (key, value, updated_by, updated_at)
VALUES ($1, $2, $3, NOW())
ON CONFLICT (key) DO UPDATE
SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = NOW();
