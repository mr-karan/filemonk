-- name: LockPersonalWorkspaceLifecycle :exec
SELECT pg_advisory_xact_lock(4273, hashtext(sqlc.arg(owner_key)::text));

-- name: GetPersonalWorkspace :one
SELECT * FROM projects WHERE personal_owner_id = $1;

-- name: CreatePersonalWorkspace :one
WITH created AS (
    INSERT INTO projects (id, name, slug, owner_id, personal_owner_id, created_by_user_id, storage_backend)
    SELECT sqlc.arg(id), 'My files', 'my-files~' || u.id::text, u.id, u.id, u.id, sqlc.arg(storage_backend)
    FROM users u
    WHERE u.id = sqlc.arg(owner_id) AND u.deleted_at IS NULL AND u.deactivated_at IS NULL
      AND NOT u.is_service_account
      AND (SELECT value = 'true'::jsonb FROM settings WHERE key = 'personal_workspaces_enabled')
    RETURNING *
), recorded AS (
    INSERT INTO personal_workspace_history (project_id) SELECT id FROM created
)
SELECT * FROM created;

-- name: RetirePersonalWorkspace :one
UPDATE projects SET personal_retired_at = statement_timestamp()
WHERE id = $1 AND personal_owner_id IS NOT NULL AND personal_retired_at IS NULL
RETURNING personal_retired_at;

-- name: GetPersonalWorkspaceRoot :one
-- trash-exempt: Retirement and purge both work with the workspace root, even in trash.
SELECT id FROM folders WHERE project_id = $1 AND parent_id IS NULL;

-- name: DeletePurgedPersonalWorkspace :exec
-- trash-exempt: The reaper already purged the root, and the project must be empty.
DELETE FROM projects p WHERE p.id = $1 AND p.personal_retired_at IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM folders f WHERE f.project_id = p.id);

-- name: CountPersonalWorkspaces :one
SELECT COUNT(*) FROM projects WHERE personal_owner_id IS NOT NULL;

-- name: ListPersonalWorkspaces :many
-- trash-exempt: Administrative offboarding usage counts retained files and versions.
SELECT p.id, u.id AS owner_id, u.name AS owner_name, u.email AS owner_email,
       s.frozen, s.retired_at, COALESCE(l.storage_quota_bytes, 0)::bigint AS quota_bytes,
       usage.file_count, usage.storage_used
FROM projects p
JOIN users u ON u.id = p.personal_owner_id
JOIN personal_workspace_status s ON s.project_id = p.id
CROSS JOIN LATERAL project_limits(p.id) l
CROSS JOIN LATERAL (
    SELECT COUNT(f.id)::bigint AS file_count, COALESCE(SUM(v.size_bytes), 0)::bigint AS storage_used
    FROM folders fo JOIN files f ON f.folder_id = fo.id
    JOIN file_storage_usage v ON v.id = f.id
    WHERE fo.project_id = p.id AND (p.personal_retired_at IS NOT NULL OR f.deleted_at IS NULL)
) usage
ORDER BY u.email, p.id
LIMIT $1 OFFSET $2;

-- name: CanPurgeExpiredWorkspaceEntry :one
SELECT NOT EXISTS (
    SELECT 1 FROM personal_workspace_status s
    WHERE s.project_id = sqlc.arg(project_id)
      AND (s.frozen OR (s.retired_at IS NOT NULL
          AND (s.retired_at > sqlc.arg(cutoff)::timestamptz OR sqlc.arg(entry_id)::uuid <> (
              SELECT id FROM folders WHERE project_id = s.project_id AND parent_id IS NULL
          ))))
)::boolean AS can_purge;
