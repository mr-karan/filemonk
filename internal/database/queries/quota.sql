-- Quota reads used by writes must lock the project row before calculating usage.
-- The team lateral join is intentionally repeated here rather than assembled
-- in Go, so sqlc owns the complete statement and its transaction semantics.

-- name: LockProjectQuota :one
SELECT CASE WHEN COALESCE(p.storage_quota_bytes, t.storage_quota_bytes) IS NULL
            THEN NULL::bigint
            ELSE COALESCE(p.storage_quota_bytes, t.storage_quota_bytes)
       END AS storage_quota_bytes
FROM projects p
LEFT JOIN LATERAL (
    SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes
    FROM groups g
    WHERE g.id = p.owner_group_id
       OR g.id IN (
           SELECT tpa.group_id FROM team_project_access tpa
           WHERE tpa.project_id = p.id
       )
) t ON TRUE
WHERE p.id = $1
FOR UPDATE OF p;

-- Retained versions of live files count toward quota. Two covering-index sums
-- keep this off the heap; it runs under the project lock on every publication.
-- name: StorageUsedForProject :one
SELECT (
    (SELECT COALESCE(SUM(f.size_bytes), 0) FROM files f JOIN folders fo ON f.folder_id = fo.id
     WHERE fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL)
  + (SELECT COALESCE(SUM(v.size_bytes), 0) FROM file_revisions v JOIN files f ON f.id = v.file_id
     WHERE v.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL)
)::bigint;
