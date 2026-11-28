-- Trash queries deliberately include deleted rows. They return only root
-- entries, because purging a folder handles its descendants as one operation.

-- name: ListTrashRoots :many
SELECT 'folder' AS kind, fo.id, fo.name,
       fo.path AS original_path, 0::bigint AS size_bytes,
       u.name AS deleted_by_name, fo.deleted_at
FROM folders fo
LEFT JOIN users u ON u.id = fo.deleted_by
WHERE fo.project_id = $1 AND fo.deleted_at IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM folders p
      WHERE p.id = fo.parent_id AND p.deleted_at = fo.deleted_at
  )
UNION ALL
SELECT 'file' AS kind, f.id, f.name,
       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
       f.size_bytes, u.name, f.deleted_at
FROM files f
JOIN folders fo ON fo.id = f.folder_id
LEFT JOIN users u ON u.id = f.deleted_by
WHERE fo.project_id = $1 AND f.deleted_at IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM folders p
      WHERE p.id = f.folder_id AND p.deleted_at = f.deleted_at
  )
ORDER BY deleted_at DESC
LIMIT $2;

-- name: GetTrashEntry :one
SELECT 'folder' AS kind, fo.id, fo.name, fo.path AS original_path,
       0::bigint AS size_bytes, u.name AS deleted_by_name, fo.deleted_at
FROM folders fo
LEFT JOIN users u ON u.id = fo.deleted_by
WHERE fo.id = $2 AND fo.project_id = $1 AND fo.deleted_at IS NOT NULL
UNION ALL
SELECT 'file', f.id, f.name,
       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
       f.size_bytes, u.name, f.deleted_at
FROM files f
JOIN folders fo ON fo.id = f.folder_id
LEFT JOIN users u ON u.id = f.deleted_by
WHERE f.id = $2 AND fo.project_id = $1 AND f.deleted_at IS NOT NULL;

-- name: TrashFile :execrows
UPDATE files f
SET deleted_at = NOW(), deleted_by = $3, updated_at = NOW()
FROM folders fo
WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
  AND f.deleted_at IS NULL;

-- name: LockFileForTrash :one
-- Locks the file row inside the trash transaction so a concurrent move cannot
-- land between the authorization check and the delete.
--
-- No join. FOR UPDATE over one goes through EvalPlanQual when the row was
-- updated by a transaction this one waited for, and the re-check can drop the
-- row even though it still matches, which surfaced as "not found" for a file
-- that had merely moved. The project is established by the caller and enforced
-- again by the delete itself.
SELECT folder_id FROM files
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE;

-- name: ProjectsWithExpiredFiles :many
-- Which projects have anything to expire, so the reaper can take each one's
-- advisory lock and work inside it rather than sweeping every project in one
-- unordered statement.
SELECT DISTINCT fo.project_id
FROM files f
JOIN folders fo ON fo.id = f.folder_id
-- statement_timestamp() rather than clock_timestamp(): it is equally fresh for
-- a statement issued now, and being stable within the statement it can still
-- serve as a range bound over the expiry index, which a volatile function
-- cannot.
WHERE f.expires_at IS NOT NULL AND f.expires_at <= statement_timestamp()
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
ORDER BY fo.project_id
LIMIT sqlc.arg('limit');

-- name: TrashExpiredFilesForProject :execrows
-- statement_timestamp() throughout, not NOW().
--
-- NOW() is the transaction's start time, and this transaction starts before it
-- waits for the project's advisory lock. Using it to test expiry would ask a
-- question about the past, and using it for deleted_at would backdate the trash
-- entry by the whole wait, cutting that much off the retention window the file
-- is owed. A long enough wait could see the same job purge what it just
-- trashed. statement_timestamp() is the time this statement began, which is
-- after the lock was granted, and it is stable across the rows it stamps, so
-- the batch still lands on one instant.
-- updated_at is deliberately absent: a BEFORE UPDATE trigger sets it, and an
-- assignment here would be silently overwritten.
UPDATE files
SET deleted_at = statement_timestamp()
WHERE id IN (
    SELECT f.id
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id
    WHERE fo.project_id = sqlc.arg('project_id')
      AND f.expires_at IS NOT NULL AND f.expires_at <= statement_timestamp()
      AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
    ORDER BY f.id
    LIMIT sqlc.arg('limit')
);

-- name: StatementNow :one
-- The database clock, read as its own statement so a caller can take it after
-- a lock wait rather than inheriting its transaction's start time.
SELECT statement_timestamp()::timestamptz;

-- name: LockProjectForTrashMutation :exec
SELECT pg_advisory_xact_lock($1, hashtext($2::text));

-- name: GetLiveFolderPathForUpdate :one
SELECT path FROM folders WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: GetLiveFolderPathForProjectForUpdate :one
SELECT path FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL FOR UPDATE;

-- name: TrashFolderSubtree :execrows
-- deleted_at comes in as a parameter rather than being read here. The caller
-- takes it after acquiring the project lock, so a long wait cannot backdate the
-- retention window, and passes the same value to TrashFolderFiles, because
-- restore finds what was deleted together by matching that exact instant.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE folders
SET deleted_at = sqlc.arg('deleted_at'), deleted_by = $2
WHERE folders.id IN (SELECT id FROM subtree) AND folders.deleted_at IS NULL;

-- name: TrashFolderFiles :execrows
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE files
SET deleted_at = sqlc.arg('deleted_at'), deleted_by = $2
WHERE files.folder_id IN (SELECT id FROM subtree) AND files.deleted_at IS NULL;

-- name: GetTrashedFileForRestore :one
SELECT f.name, f.folder_id, (fo.deleted_at IS NOT NULL)::boolean AS folder_deleted, usage.size_bytes
FROM files f
JOIN file_storage_usage usage ON usage.id = f.id
JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = $1 AND fo.project_id = $2 AND f.deleted_at IS NOT NULL
FOR UPDATE OF f;

-- name: RestoreFile :exec
UPDATE files
SET deleted_at = NULL, deleted_by = NULL, folder_id = $2, name = $3,
    expires_at = CASE WHEN expires_at <= statement_timestamp() THEN NULL ELSE expires_at END,
    updated_at = NOW()
WHERE id = $1;

-- name: GetTrashedFolderForRestore :one
SELECT fo.name, fo.path, fo.deleted_at, fo.parent_id,
       COALESCE(p.deleted_at IS NOT NULL, FALSE)::boolean AS parent_deleted
FROM folders fo
LEFT JOIN folders p ON p.id = fo.parent_id
WHERE fo.id = $1 AND fo.project_id = $2 AND fo.deleted_at IS NOT NULL
FOR UPDATE OF fo;

-- name: RestoreFolderIncomingSize :one
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
SELECT COALESCE(SUM(usage.size_bytes), 0)::bigint
FROM files f
JOIN file_storage_usage usage ON usage.id = f.id
WHERE f.folder_id IN (SELECT id FROM subtree) AND f.deleted_at = $2;

-- name: RestoreFolder :exec
UPDATE folders
SET deleted_at = NULL, deleted_by = NULL,
    parent_id = $2, name = $3, path = $4, updated_at = NOW()
WHERE id = $1;

-- name: MoveRestoredFolderDescendants :execrows
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE folders
SET path = $2::text || SUBSTRING(folders.path FROM LENGTH($3::text) + 1), updated_at = NOW()
WHERE folders.id IN (SELECT id FROM subtree) AND folders.id <> $1;

-- name: RestoreFolderSubtree :execrows
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE folders
SET deleted_at = NULL, deleted_by = NULL, updated_at = NOW()
WHERE folders.id IN (SELECT id FROM subtree) AND folders.deleted_at = $2;

-- name: RestoreFolderFiles :execrows
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE files
SET deleted_at = NULL, deleted_by = NULL,
    expires_at = CASE WHEN expires_at <= statement_timestamp() THEN NULL ELSE expires_at END,
    updated_at = NOW()
WHERE files.folder_id IN (SELECT id FROM subtree) AND files.deleted_at = $2;

-- name: PurgeFile :one
DELETE FROM files f
USING folders fo
WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
  AND f.deleted_at IS NOT NULL
RETURNING f.storage_key;

-- name: GetTrashedFolderForPurge :one
SELECT TRUE FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NOT NULL
FOR UPDATE;

-- name: ListFolderStorageKeys :many
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
SELECT files.storage_key FROM files WHERE files.folder_id IN (SELECT id FROM subtree);

-- name: PurgeFolder :exec
DELETE FROM folders WHERE id = $1;

-- name: ListExpiredTrash :many
SELECT 'folder' AS kind, fo.id, fo.name, fo.path AS original_path,
       0::bigint AS size_bytes, fo.deleted_at,
       p.id AS project_id, p.storage_backend AS backend
FROM folders fo
JOIN projects p ON p.id = fo.project_id
WHERE fo.deleted_at IS NOT NULL AND fo.deleted_at <= sqlc.arg('cutoff')
  AND (fo.deleted_at, fo.id, 'folder'::text) > (
      COALESCE(sqlc.narg('after_deleted_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('after_id')::uuid, '00000000-0000-0000-0000-000000000000'),
      sqlc.arg('after_kind')::text
  )
  AND NOT EXISTS (
      SELECT 1 FROM folders pa
      WHERE pa.id = fo.parent_id AND pa.deleted_at = fo.deleted_at
  )
UNION ALL
SELECT 'file', f.id, f.name,
       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
       f.size_bytes, f.deleted_at, p.id, p.storage_backend
FROM files f
JOIN folders fo ON fo.id = f.folder_id
JOIN projects p ON p.id = fo.project_id
WHERE f.deleted_at IS NOT NULL AND f.deleted_at <= sqlc.arg('cutoff')
  AND (f.deleted_at, f.id, 'file'::text) > (
      COALESCE(sqlc.narg('after_deleted_at')::timestamptz, '-infinity'),
      COALESCE(sqlc.narg('after_id')::uuid, '00000000-0000-0000-0000-000000000000'),
      sqlc.arg('after_kind')::text
  )
  AND NOT EXISTS (
      SELECT 1 FROM folders pa
      WHERE pa.id = f.folder_id AND pa.deleted_at = f.deleted_at
  )
ORDER BY deleted_at, id, kind
LIMIT sqlc.arg('batch_size');

-- name: GetRootFolderID :one
SELECT id FROM folders WHERE project_id = $1 AND path = '/' AND deleted_at IS NULL;
