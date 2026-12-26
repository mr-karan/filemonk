-- Every query here that answers "what is in this project" carries
-- deleted_at IS NULL. A trashed file keeps its row and its object, so a query
-- that forgets the predicate does not fail — it quietly shows a deleted file
-- in one surface and nowhere else, which reads as the delete having half
-- worked. The exceptions are marked where they are.

-- name: CreateFile :one
INSERT INTO files (id, folder_id, name, size_bytes, mime_type, storage_key, checksum_sha256, metadata, expires_at, uploaded_by)
VALUES (sqlc.arg(id), sqlc.arg(folder_id), sqlc.arg(name), sqlc.arg(size_bytes), sqlc.arg(mime_type),
        sqlc.arg(storage_key), sqlc.arg(checksum_sha256), sqlc.narg(metadata), sqlc.narg(expires_at), sqlc.arg(uploaded_by))
RETURNING *;

-- name: GetFileByID :one
SELECT * FROM files
WHERE id = $1 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());
-- name: UpdateFileFields :one
UPDATE files
SET name = COALESCE(sqlc.narg('name'), name),
    folder_id = COALESCE(sqlc.narg('folder_id'), folder_id),
    metadata = COALESCE(sqlc.narg('metadata'), metadata),
    expires_at = CASE WHEN sqlc.arg('clear_ttl')::boolean THEN NULL
                      ELSE COALESCE(sqlc.narg('expires_at'), expires_at) END
WHERE id = sqlc.arg('id') AND deleted_at IS NULL
RETURNING *;

-- name: ListFilesByFolder :many
SELECT * FROM files
WHERE folder_id = sqlc.arg(folder_id) AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())
ORDER BY name
LIMIT sqlc.narg(max_rows)::integer OFFSET sqlc.arg(skip_rows)::integer;

-- name: GetFileByNameInFolder :one
SELECT * FROM files
WHERE folder_id = $1 AND name = $2 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());
-- name: GetProjectIDForFile :one
-- trash-exempt: the answer is the same for a trashed row, and the trash needs it.
SELECT fo.project_id
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE f.id = $1;

-- name: ListFilesByFolderPath :many
-- Both sides need the predicate: the file may be trashed on its own, or its
-- folder may have been trashed with everything under it. This feeds the folder
-- zip walk and WebDAV, where a stale row means a deleted file downloading.
SELECT sqlc.embed(f), fo.path as folder_path
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1
  AND path_within(fo.path, sqlc.arg(path)::text)
  AND f.deleted_at IS NULL
  AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
ORDER BY fo.path, f.name
LIMIT NULLIF(sqlc.arg(max_rows)::integer, 0);

-- name: GetFileByIDForProject :one
SELECT sqlc.embed(f), fo.path AS folder_path
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE f.id = $1 AND fo.project_id = $2
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW());

-- name: GetFileWithProject :one
SELECT sqlc.embed(f), sqlc.embed(p), fo.path AS folder_path
FROM files f
JOIN folders fo ON f.folder_id = fo.id
JOIN projects p ON fo.project_id = p.id
WHERE f.id = $1
  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW());

-- name: GetFolderPathForFileSearch :one
SELECT path FROM folders
WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL;

-- name: GetFileForMutationForUpdate :one
-- No join, so waiting on the file's row lock cannot invalidate a match
-- merely because its parent changed. The caller checks the project separately.
SELECT * FROM files
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE;
