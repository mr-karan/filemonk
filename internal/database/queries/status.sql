-- name: StatusProjectUsage :many
-- trash-exempt: Trash is one of the sizes, and an old version of a file in the trash counts as trash.
-- live_bytes + version_bytes equals project_storage_used, which reads the files
-- of one project at a time and is too slow for all projects.
WITH stored AS (
    SELECT fo.project_id,
           COUNT(*) FILTER (WHERE f.deleted_at IS NULL) AS live_files,
           SUM(f.size_bytes) FILTER (WHERE f.deleted_at IS NULL) AS live_bytes,
           COUNT(*) FILTER (WHERE f.deleted_at IS NOT NULL) AS trash_files,
           SUM(f.size_bytes) FILTER (WHERE f.deleted_at IS NOT NULL) AS trash_bytes,
           COUNT(*) FILTER (WHERE f.deleted_at IS NULL AND f.content_created_at >= sqlc.arg(added_since)) AS added_files,
           SUM(f.size_bytes) FILTER (WHERE f.deleted_at IS NULL AND f.content_created_at >= sqlc.arg(added_since)) AS added_bytes
    FROM files f JOIN folders fo ON fo.id = f.folder_id
    GROUP BY fo.project_id
), versions AS (
    SELECT v.project_id,
           COUNT(*) FILTER (WHERE trashed.id IS NULL) AS versions,
           SUM(v.size_bytes) FILTER (WHERE trashed.id IS NULL) AS version_bytes,
           SUM(v.size_bytes) FILTER (WHERE trashed.id IS NOT NULL) AS trash_bytes
    FROM file_revisions v LEFT JOIN files trashed ON trashed.id = v.file_id AND trashed.deleted_at IS NOT NULL
    GROUP BY v.project_id
)
SELECT p.name, p.slug, p.storage_backend,
       (p.personal_owner_id IS NOT NULL)::boolean AS personal,
       owner.name AS owner_name,
       COALESCE(l.storage_quota_bytes, 0)::bigint AS limit_bytes,
       COALESCE(s.live_files, 0)::bigint AS live_files,
       COALESCE(s.live_bytes, 0)::bigint AS live_bytes,
       COALESCE(v.versions, 0)::bigint AS versions,
       COALESCE(v.version_bytes, 0)::bigint AS version_bytes,
       COALESCE(s.trash_files, 0)::bigint AS trash_files,
       (COALESCE(s.trash_bytes, 0) + COALESCE(v.trash_bytes, 0))::bigint AS trash_bytes,
       COALESCE(s.added_files, 0)::bigint AS added_files,
       COALESCE(s.added_bytes, 0)::bigint AS added_bytes
FROM projects p
JOIN users owner ON owner.id = p.owner_id
CROSS JOIN LATERAL project_limits(p.id) l
LEFT JOIN stored s ON s.project_id = p.id
LEFT JOIN versions v ON v.project_id = p.id
ORDER BY COALESCE(s.live_bytes, 0) + COALESCE(v.version_bytes, 0) DESC, p.slug;

-- name: StatusFileFindings :many
-- A scan that is still running already counts what it found. For the other two
-- columns see SaveReconciliationCursor.
SELECT name, GREATEST(cycle_findings, last_cycle_findings)::bigint AS findings,
       (last_created_at IS NOT NULL)::boolean AS running,
       (updated_at = '-infinity')::boolean AS unread
FROM reconciliation_cursors WHERE name IN ('missing_objects', 'checksum');

-- name: CountFailedObjectDeletions :one
SELECT COUNT(*) FROM pending_object_deletions WHERE attempts > 0;

-- name: StatusDatabaseBytes :one
SELECT pg_database_size(current_database())::bigint;

-- name: StatusLargestTables :many
-- The size of a table includes its indexes.
SELECT c.relname::text AS name, pg_total_relation_size(c.oid)::bigint AS bytes
FROM pg_catalog.pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r'
ORDER BY bytes DESC, name LIMIT sqlc.arg(row_limit);

-- name: StatusActivity :one
-- file.revision.create is not an upload of its own: file.upload is recorded too.
-- One ZIP download is one entry.
SELECT COUNT(DISTINCT a.user_id) FILTER (WHERE NOT u.is_service_account AND (a.action LIKE 'file.%' OR a.action LIKE 'folder.%' OR a.action LIKE 'share.%')) AS people,
       COUNT(*) FILTER (WHERE a.action IN ('file.upload', 'share.upload')) AS uploads,
       COUNT(*) FILTER (WHERE a.action IN ('file.download', 'file.revision.download', 'share.access')) AS downloads,
       COUNT(*) FILTER (WHERE a.metadata->>'via' = 'mcp') AS agent_actions,
       -- The apps that ListOAuthConnections shows, for everyone.
       (SELECT COUNT(*) FROM oauth_connections c WHERE c.revoked_at IS NULL AND EXISTS (
           SELECT 1 FROM oauth_tokens t
           WHERE t.connection_id = c.id AND t.kind <> 'code' AND t.used_at IS NULL AND t.expires_at > NOW()
       )) AS connected_apps
FROM audit_logs a LEFT JOIN users u ON u.id = a.user_id
WHERE a.created_at >= sqlc.arg(since)::timestamptz;

-- name: StatusPeople :one
SELECT COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status = 'active') AS can_sign_in,
       COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status = 'active' AND u.last_sign_in_at >= sqlc.arg(week_ago)::timestamptz) AS signed_in_7_days,
       COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status = 'active' AND u.last_sign_in_at >= sqlc.arg(month_ago)::timestamptz) AS signed_in_30_days,
       COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status IN ('active', 'invited') AND u.last_sign_in_at IS NULL) AS never_signed_in,
       COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status = 'pending') AS waiting,
       COUNT(*) FILTER (WHERE NOT u.is_service_account AND s.status = 'deactivated') AS deactivated,
       COUNT(*) FILTER (WHERE u.is_service_account) AS service_accounts
FROM users u JOIN user_account_status s ON s.user_id = u.id;

-- name: StatusLargestUploaders :many
SELECT u.name, u.last_sign_in_at, COUNT(*) AS files, SUM(f.size_bytes)::bigint AS bytes
FROM files f JOIN users u ON u.id = f.uploaded_by
WHERE f.deleted_at IS NULL AND u.deleted_at IS NULL AND NOT u.is_service_account
GROUP BY u.id
ORDER BY bytes DESC, u.id LIMIT sqlc.arg(row_limit);
