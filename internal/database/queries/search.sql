-- name: SearchProjectEntries :many
WITH matches AS MATERIALIZED (
    SELECT 'file'::text AS kind, f.id, f.name
    FROM files f JOIN folders fo ON fo.id = f.folder_id
    WHERE fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
      AND (f.expires_at IS NULL OR f.expires_at > NOW())
      AND sqlc.arg(kind)::text <> 'folder'
      AND f.name ILIKE sqlc.arg(name_pattern)::text ESCAPE '\'
      AND (sqlc.narg(modified_from)::timestamptz IS NULL OR f.updated_at >= sqlc.narg(modified_from))
      AND (sqlc.narg(modified_before)::timestamptz IS NULL OR f.updated_at < sqlc.narg(modified_before))
      AND (sqlc.narg(folder_path)::text IS NULL OR path_within(fo.path, sqlc.narg(folder_path)))
      AND (sqlc.arg(mime_pattern)::text = '' OR f.mime_type LIKE sqlc.arg(mime_pattern) ESCAPE '\')
      AND (sqlc.narg(uploader)::uuid IS NULL OR f.uploaded_by = sqlc.narg(uploader))
      AND (sqlc.narg(min_size)::bigint IS NULL OR f.size_bytes >= sqlc.narg(min_size))
      AND (sqlc.narg(max_size)::bigint IS NULL OR f.size_bytes <= sqlc.narg(max_size))
    UNION ALL
    SELECT 'folder'::text AS kind, f.id, f.name FROM folders f
    WHERE f.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL AND f.parent_id IS NOT NULL
      AND sqlc.arg(kind)::text <> 'file' AND NOT sqlc.arg(file_only)::boolean
      AND f.name ILIKE sqlc.arg(name_pattern)::text ESCAPE '\'
      AND (sqlc.narg(modified_from)::timestamptz IS NULL OR f.updated_at >= sqlc.narg(modified_from))
      AND (sqlc.narg(modified_before)::timestamptz IS NULL OR f.updated_at < sqlc.narg(modified_before))
      AND (sqlc.narg(folder_path)::text IS NULL OR (f.path <> sqlc.narg(folder_path) AND path_within(f.path, sqlc.narg(folder_path))))
), page AS (
    SELECT * FROM matches ORDER BY kind DESC, lower(name), name, id LIMIT sqlc.arg(page_limit) OFFSET sqlc.arg(page_offset)
)
SELECT totals.total, COALESCE(page.kind, '')::text AS kind,
       COALESCE(page.id, '00000000-0000-0000-0000-000000000000')::uuid AS id
FROM (SELECT COUNT(*) AS total FROM matches) totals LEFT JOIN page ON TRUE
ORDER BY page.kind DESC, lower(page.name), page.name, page.id;

-- name: GetSearchFiles :many
SELECT * FROM files WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY array_position(sqlc.arg(ids)::uuid[], id);

-- name: GetSearchFolders :many
SELECT * FROM folders WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY array_position(sqlc.arg(ids)::uuid[], id);

-- name: ListSearchUploaders :many
SELECT DISTINCT u.id, u.name FROM files f
JOIN folders fo ON fo.id = f.folder_id JOIN users u ON u.id = f.uploaded_by
WHERE fo.project_id = sqlc.arg(project_id) AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
  AND (f.expires_at IS NULL OR f.expires_at > NOW())
ORDER BY u.name, u.id LIMIT 100;
