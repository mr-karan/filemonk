-- Trash queries deliberately include deleted rows. They return only root
-- entries, because purging a folder handles its descendants as one operation.

-- name: ListTrashRoots :many
-- trash-exempt: The trash view lists only deleted entries.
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
ORDER BY deleted_at DESC, id
LIMIT $2 OFFSET $3;

-- name: CountTrashRoots :one
-- trash-exempt: The trash view counts the entries that ListTrashRoots returns.
SELECT (
    (SELECT COUNT(*) FROM folders fo
     WHERE fo.project_id = $1 AND fo.deleted_at IS NOT NULL
       AND NOT EXISTS (
           SELECT 1 FROM folders p
           WHERE p.id = fo.parent_id AND p.deleted_at = fo.deleted_at
       ))
  + (SELECT COUNT(*) FROM files f
     JOIN folders fo ON fo.id = f.folder_id
     WHERE fo.project_id = $1 AND f.deleted_at IS NOT NULL
       AND NOT EXISTS (
           SELECT 1 FROM folders p
           WHERE p.id = f.folder_id AND p.deleted_at = f.deleted_at
       ))
)::bigint AS total;

-- name: GetTrashEntry :one
-- trash-exempt: Restore and purge look up an entry in the trash.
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
-- trash-exempt: The folder join supplies project ownership; the update filters the live file.
UPDATE files f
SET deleted_at = statement_timestamp(), deleted_by = $3, updated_at = statement_timestamp()
FROM folders fo
WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
  AND f.deleted_at IS NULL;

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
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id AND s.frozen)
ORDER BY fo.project_id
LIMIT sqlc.arg('limit');

-- name: TrashExpiredFilesForProject :execrows
-- trash-exempt: The update is limited to live file IDs locked by the candidate query.
-- NOW() is the transaction start time, before any advisory lock wait.
-- Backdating deleted_at by that wait would shorten the trash retention
-- window. statement_timestamp() is stable across the rows in the batch.
-- A BEFORE UPDATE trigger overwrites updated_at.
UPDATE files
SET deleted_at = statement_timestamp()
WHERE id IN (
    SELECT f.id
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id
    WHERE fo.project_id = sqlc.arg('project_id')
      AND f.expires_at IS NOT NULL AND f.expires_at <= statement_timestamp()
      AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id AND s.frozen)
    ORDER BY f.id
    LIMIT sqlc.arg('limit')
);

-- name: StatementNow :one
-- The caller reads this after the lock wait. The transaction time can predate it.
SELECT statement_timestamp()::timestamptz;

-- name: TrashFolderSubtree :execrows
-- trash-exempt: Walk through all descendants. Only currently live folders get the new deletion stamp.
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
-- trash-exempt: Walk through all descendants and keep the earlier stamp on already trashed files.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE files
SET deleted_at = sqlc.arg('deleted_at'), deleted_by = $2
WHERE files.folder_id IN (SELECT id FROM subtree) AND files.deleted_at IS NULL;

-- name: GetTrashedFileForRestore :one
-- trash-exempt: Restore needs the trashed file and the current state of its original folder.
SELECT f.name, f.folder_id, (fo.deleted_at IS NOT NULL)::boolean AS folder_deleted
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE f.id = $1 AND fo.project_id = $2 AND f.deleted_at IS NOT NULL
FOR UPDATE OF f;

-- name: RestoreFile :exec
-- trash-exempt: The caller has locked the trashed file it is restoring.
UPDATE files
SET deleted_at = NULL, deleted_by = NULL, folder_id = $2, name = $3,
    expires_at = LEAST(CASE WHEN expires_at > statement_timestamp() THEN expires_at END, sqlc.narg(expiry_limit)::timestamptz),
    updated_at = NOW()
WHERE id = $1;

-- name: GetTrashedFolderForRestore :one
-- trash-exempt: Restore needs the trashed folder and the current state of its original parent.
SELECT fo.name, fo.path, fo.deleted_at, fo.parent_id,
       COALESCE(p.deleted_at IS NOT NULL, FALSE)::boolean AS parent_deleted
FROM folders fo
LEFT JOIN folders p ON p.id = fo.parent_id
WHERE fo.id = $1 AND fo.project_id = $2 AND fo.deleted_at IS NOT NULL
FOR UPDATE OF fo;

-- name: RestoreFileIncomingSizes :many
SELECT uploaded_by, SUM(size_bytes)::bigint AS size_bytes
FROM file_revision_storage WHERE file_id = $1
GROUP BY uploaded_by;

-- name: RestoreFolderIncomingSizes :many
-- trash-exempt: Quota must account for trashed files whose deletion stamp matches this restore.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
SELECT v.uploaded_by, SUM(v.size_bytes)::bigint AS size_bytes
FROM files f
JOIN file_revision_storage v ON v.file_id = f.id
WHERE f.folder_id IN (SELECT id FROM subtree) AND f.deleted_at = $2
GROUP BY v.uploaded_by;

-- name: RestoreFolder :exec
-- trash-exempt: The caller has locked the trashed folder it is restoring.
UPDATE folders
SET deleted_at = NULL, deleted_by = NULL,
    parent_id = $2, name = $3, path = $4, updated_at = NOW()
WHERE id = $1;

-- name: MoveRestoredFolderDescendants :execrows
-- trash-exempt: All descendants move with their parent even if they remain in the trash.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = sqlc.arg(id)
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE folders
SET path = sqlc.arg(new_path)::text || SUBSTRING(folders.path FROM LENGTH(sqlc.arg(old_path)::text) + 1), updated_at = NOW()
WHERE folders.id IN (SELECT id FROM subtree) AND folders.id <> sqlc.arg(id);

-- name: RestoreFolderSubtree :execrows
-- trash-exempt: Only folders with the root deletion stamp come back.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE folders
SET deleted_at = NULL, deleted_by = NULL, updated_at = NOW()
WHERE folders.id IN (SELECT id FROM subtree) AND folders.deleted_at = $2;

-- name: RestoreFolderFiles :execrows
-- trash-exempt: Only files with the root deletion stamp come back.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
UPDATE files
SET deleted_at = NULL, deleted_by = NULL,
    expires_at = LEAST(CASE WHEN expires_at > statement_timestamp() THEN expires_at END, sqlc.narg(expiry_limit)::timestamptz),
    updated_at = NOW()
WHERE files.folder_id IN (SELECT id FROM subtree) AND files.deleted_at = $2;

-- name: DeletePurgedEntryShares :exec
-- trash-exempt: The caller purges this entry and everything below it.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = sqlc.arg(entry_id)
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
), purged AS (
    SELECT 'folder'::resource_type AS kind, subtree.id FROM subtree
    UNION ALL
    SELECT 'file'::resource_type, files.id FROM files WHERE files.folder_id IN (SELECT id FROM subtree)
    UNION ALL
    SELECT 'file'::resource_type, sqlc.arg(entry_id)::uuid
), purged_grants AS (
    DELETE FROM share_grants sg USING purged
    WHERE sg.resource_type = purged.kind AND sg.resource_id = purged.id
    RETURNING 1
)
DELETE FROM share_links sl USING purged
WHERE sl.resource_type = purged.kind AND sl.resource_id = purged.id;

-- name: PurgeFile :one
-- trash-exempt: Purge removes trashed files and returns their object keys.
DELETE FROM files f
USING folders fo
WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
  AND f.deleted_at IS NOT NULL
RETURNING f.storage_key;

-- name: GetTrashedFolderForPurge :one
-- trash-exempt: Purge locks the trashed folder before collecting its keys.
SELECT TRUE FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NOT NULL
FOR UPDATE;

-- name: ListFolderStorageKeys :many
-- trash-exempt: Cascading purge needs every key in the subtree.
WITH RECURSIVE subtree AS (
    SELECT folders.id FROM folders WHERE folders.id = $1
    UNION ALL
    SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
)
SELECT files.storage_key FROM files WHERE files.folder_id IN (SELECT id FROM subtree);

-- name: PurgeFolder :exec
-- trash-exempt: Purge deletes the trashed folder already locked by the caller.
DELETE FROM folders WHERE id = $1;

-- name: ListExpiredTrash :many
-- trash-exempt: The reaper scans expired trash roots.
SELECT 'folder' AS kind, fo.id, fo.deleted_at, fo.project_id, fo.path AS original_path
FROM folders fo
WHERE fo.deleted_at IS NOT NULL AND fo.deleted_at <= sqlc.arg('cutoff')
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id
      AND (s.frozen OR (s.retired_at IS NOT NULL AND fo.parent_id IS NOT NULL)))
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
SELECT 'file', f.id, f.deleted_at, fo.project_id,
       rtrim(fo.path, '/') || '/' || f.name
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE f.deleted_at IS NOT NULL AND f.deleted_at <= sqlc.arg('cutoff')
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = fo.project_id
      AND (s.frozen OR s.retired_at IS NOT NULL))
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
