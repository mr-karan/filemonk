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
