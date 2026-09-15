-- name: UpsertShareGrant :one
INSERT INTO share_grants (id, project_id, resource_type, resource_id, subject_type, subject_id, role, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (resource_type, resource_id, subject_type, subject_id)
DO UPDATE SET role = EXCLUDED.role
RETURNING *;

-- name: UpsertShareGrantWithRoleID :one
INSERT INTO share_grants (id, project_id, resource_type, resource_id, subject_type, subject_id, role_id, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (resource_type, resource_id, subject_type, subject_id)
DO UPDATE SET role_id = EXCLUDED.role_id
RETURNING *;

-- name: GetShareGrantByID :one
SELECT * FROM share_grants WHERE id = $1;

-- name: ListShareGrantsByResource :many
SELECT * FROM share_grants
WHERE resource_type = $1 AND resource_id = $2
ORDER BY created_at DESC;

-- name: ListShareGrantsByResourceWithRole :many
SELECT sqlc.embed(sg), rr.slug AS role_slug, rr.display_name AS role_name
FROM share_grants sg
JOIN rbac_roles rr ON rr.id = sg.role_id
WHERE sg.resource_type = $1 AND sg.resource_id = $2
ORDER BY sg.created_at DESC;

-- name: DeleteShareGrant :one
DELETE FROM share_grants WHERE id = $1 RETURNING id;

-- name: GetMaxShareGrantRoleForFile :one
SELECT rr.slug
FROM share_grants sg
JOIN rbac_roles rr ON rr.id = sg.role_id
LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
WHERE sg.resource_type = 'file' AND sg.resource_id = $2
  AND sg.project_id = $3
  AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
ORDER BY rr.rank DESC, rr.display_name, rr.id
LIMIT 1;

-- name: GetMaxShareGrantRoleForFolderPath :one
SELECT rr.slug
FROM share_grants sg
JOIN rbac_roles rr ON rr.id = sg.role_id
JOIN folders fo
  ON sg.resource_type = 'folder' AND sg.resource_id = fo.id
  AND fo.project_id = sg.project_id
  AND fo.deleted_at IS NULL
LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
WHERE ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
  AND sg.project_id = $2
  AND (
      fo.path = '/'
      OR $3 = fo.path
      OR $3 LIKE replace(replace(replace(fo.path, '\', '\\'), '%', '\%'), '_', '\_') || '/%' ESCAPE '\'
  )
ORDER BY rr.rank DESC, rr.display_name, rr.id
LIMIT 1;

-- name: SubtreeHasShareGrantRootForSubject :one
-- Whether deleting this folder would take a grant root of the caller's with it.
-- A grant root is the thing that was shared: the grantee works inside it, but
-- removing it is the granter's call. The whole subtree counts, because a delete
-- trashes every folder below the target too — checking only the named folder
-- let a caller destroy a separately granted folder by deleting its parent.
SELECT EXISTS (
    SELECT 1
    FROM share_grants sg
    JOIN folders fo
      ON fo.id = sg.resource_id
      AND fo.project_id = sg.project_id
      AND fo.deleted_at IS NULL
    LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
    WHERE sg.resource_type = 'folder'
      AND sg.project_id = sqlc.arg('project_id')
      AND ((sg.subject_type = 'user' AND sg.subject_id = sqlc.arg('subject_id')) OR (sg.subject_type = 'group' AND gm.user_id = sqlc.arg('subject_id')))
      AND (
          fo.path = sqlc.arg('path')::text
          OR fo.path LIKE replace(replace(replace(sqlc.arg('path')::text, '\', '\\'), '%', '\%'), '_', '\_') || '/%' ESCAPE '\'
      )
);

-- name: GetMaxShareGrantRolesForFolderPaths :many
WITH requested(path) AS (SELECT unnest(sqlc.arg('paths')::text[]))
SELECT requested.path::text AS path, roles.slug
FROM requested
JOIN LATERAL (
         SELECT rr.slug
         FROM share_grants sg
         JOIN rbac_roles rr ON rr.id = sg.role_id
         JOIN folders fo
           ON sg.resource_type = 'folder' AND sg.resource_id = fo.id
           AND fo.project_id = sg.project_id AND fo.deleted_at IS NULL
         LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
           WHERE ((sg.subject_type = 'user' AND sg.subject_id = sqlc.arg('subject_id')) OR (sg.subject_type = 'group' AND gm.user_id = sqlc.arg('subject_id')))
           AND sg.project_id = sqlc.arg('project_id')
           AND (fo.path = '/' OR requested.path = fo.path OR requested.path LIKE replace(replace(replace(fo.path, '\', '\\'), '%', '\%'), '_', '\_') || '/%' ESCAPE '\')
         ORDER BY rr.rank DESC, rr.display_name, rr.id
         LIMIT 1
) roles ON TRUE;

-- name: CountSharedFiles :one
SELECT COUNT(*) FROM (
    SELECT sg.resource_id
    FROM share_grants sg
    JOIN files f ON f.id = sg.resource_id AND f.deleted_at IS NULL
    JOIN folders fo ON fo.id = f.folder_id AND fo.deleted_at IS NULL
    LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
    WHERE sg.resource_type = 'file'
      AND (f.expires_at IS NULL OR f.expires_at > NOW())
      AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
    GROUP BY sg.resource_id
) AS shared_files;

-- name: ListSharedFiles :many
WITH grants AS (
    SELECT DISTINCT ON (sg.resource_id) sg.resource_id, rr.slug AS role, rr.display_name AS role_name
    FROM share_grants sg
    JOIN rbac_roles rr ON rr.id = sg.role_id
    LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
    WHERE sg.resource_type = 'file'
      AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
    ORDER BY sg.resource_id, rr.rank DESC, rr.display_name, rr.id
)
SELECT g.resource_id, g.role, g.role_name,
       f.id, f.folder_id, f.name, f.size_bytes, f.mime_type, f.storage_key, f.checksum_sha256, f.metadata, f.uploaded_by, f.created_at, f.updated_at,
       fo.path AS folder_path, fo.project_id, p.slug AS project_slug, p.name AS project_name
FROM grants g
JOIN files f ON f.id = g.resource_id AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > NOW())
JOIN folders fo ON f.folder_id = fo.id AND fo.deleted_at IS NULL
JOIN projects p ON fo.project_id = p.id
ORDER BY f.updated_at DESC
LIMIT $2 OFFSET $3;

-- name: CountSharedFolders :one
SELECT COUNT(*) FROM (
    SELECT sg.resource_id
    FROM share_grants sg
    JOIN folders fo ON fo.id = sg.resource_id AND fo.deleted_at IS NULL
    LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
    WHERE sg.resource_type = 'folder'
      AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
    GROUP BY sg.resource_id
) AS shared_folders;

-- name: ListSharedFolders :many
WITH grants AS (
    SELECT DISTINCT ON (sg.resource_id) sg.resource_id, rr.slug AS role, rr.display_name AS role_name
    FROM share_grants sg
    JOIN rbac_roles rr ON rr.id = sg.role_id
    LEFT JOIN group_members gm ON sg.subject_type = 'group' AND sg.subject_id = gm.group_id
    WHERE sg.resource_type = 'folder'
      AND ((sg.subject_type = 'user' AND sg.subject_id = $1) OR (sg.subject_type = 'group' AND gm.user_id = $1))
    ORDER BY sg.resource_id, rr.rank DESC, rr.display_name, rr.id
)
SELECT g.resource_id, g.role, g.role_name,
       fo.id, fo.project_id, fo.parent_id, fo.name, fo.path, fo.created_by, fo.created_at, fo.updated_at,
       p.slug AS project_slug, p.name AS project_name
FROM grants g
JOIN folders fo ON fo.id = g.resource_id AND fo.deleted_at IS NULL
JOIN projects p ON fo.project_id = p.id
ORDER BY fo.updated_at DESC
LIMIT $2 OFFSET $3;
