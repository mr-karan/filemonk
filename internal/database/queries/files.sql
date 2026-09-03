-- Every query here that answers "what is in this project" carries
-- deleted_at IS NULL. A trashed file keeps its row and its object, so a query
-- that forgets the predicate does not fail — it quietly shows a deleted file
-- in one surface and nowhere else, which reads as the delete having half
-- worked. The exceptions are marked where they are.

-- name: CreateFile :one
INSERT INTO files (id, folder_id, name, size_bytes, mime_type, storage_key, checksum_sha256, metadata, expires_at, uploaded_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetFileByID :one
SELECT * FROM files
WHERE id = $1 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());
-- name: UpdateFile :one
UPDATE files
SET name = $2, folder_id = $3, metadata = $4, expires_at = $5, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;
-- name: DeleteFile :exec
-- trash-exempt: hard delete.
-- Unfiltered on purpose: this is the hard delete, and purging trash is one of
-- its callers.
DELETE FROM files WHERE id = $1;

-- name: ListFilesByFolder :many
SELECT * FROM files
WHERE folder_id = $1 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())
ORDER BY name;

-- name: GetFileByNameInFolder :one
SELECT * FROM files
WHERE folder_id = $1 AND name = $2 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());
-- name: GetProjectIDForFile :one
-- trash-exempt: the answer is the same for a trashed row, and the trash needs it.
-- Which project a row belongs to does not change when it is trashed, and the
-- trash endpoints need the answer for rows that are.
SELECT fo.project_id
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE f.id = $1;

-- name: SearchFiles :many
SELECT f.* FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1
  AND f.name ILIKE $2
  AND f.deleted_at IS NULL
  AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
ORDER BY f.name
LIMIT $3 OFFSET $4;

-- name: CountSearchFiles :one
SELECT COUNT(*) FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1
  AND f.name ILIKE $2
  AND f.deleted_at IS NULL
  AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW());
-- name: ListFilesByFolderPath :many
-- Both sides need the predicate: the file may be trashed on its own, or its
-- folder may have been trashed with everything under it. This feeds the folder
-- zip walk and WebDAV, where a stale row means a deleted file downloading.
SELECT f.*, fo.path as folder_path
FROM files f
JOIN folders fo ON f.folder_id = fo.id
WHERE fo.project_id = $1
  AND (fo.path = $2 OR fo.path LIKE $3::text ESCAPE '\')
  AND f.deleted_at IS NULL
  AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
ORDER BY fo.path, f.name;
