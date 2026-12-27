-- name: UpsertShareGrantWithRoleID :one
INSERT INTO share_grants (id, project_id, resource_type, resource_id, subject_type, subject_id, role_id, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (resource_type, resource_id, subject_type, subject_id)
DO UPDATE SET role_id = EXCLUDED.role_id
RETURNING *;

-- name: GetShareGrantByID :one
SELECT sqlc.embed(sg), rr.slug AS role_slug, rr.display_name AS role_name
FROM share_grants sg JOIN rbac_roles rr ON rr.id = sg.role_id
WHERE sg.id = $1;

-- name: ListShareGrantsByResourceWithRole :many
SELECT sqlc.embed(sg), rr.slug AS role_slug, rr.display_name AS role_name
FROM share_grants sg
JOIN rbac_roles rr ON rr.id = sg.role_id
WHERE sg.resource_type = $1 AND sg.resource_id = $2
ORDER BY sg.created_at DESC;

-- name: DeleteShareGrant :one
DELETE FROM share_grants WHERE id = $1 RETURNING id;

-- name: DeleteShareGrantsForGroup :many
-- trash-exempt: A grant on an item in the trash still counts, because a restore brings it back.
WITH removed AS (
    DELETE FROM share_grants WHERE subject_type = 'group' AND subject_id = $1
    RETURNING id, project_id, resource_type, resource_id, role_id
)
SELECT removed.id, removed.project_id, removed.resource_type, removed.resource_id, removed.role_id, rr.slug AS role_slug,
       COALESCE(f.name, fo.name, '')::text AS name,
       COALESCE(rtrim(parent.path, '/') || '/' || f.name, fo.path, '')::text AS path
FROM removed
JOIN rbac_roles rr ON rr.id = removed.role_id
LEFT JOIN files f ON removed.resource_type = 'file' AND f.id = removed.resource_id
LEFT JOIN folders parent ON parent.id = f.folder_id
LEFT JOIN folders fo ON removed.resource_type = 'folder' AND fo.id = removed.resource_id
ORDER BY removed.id;

-- name: SubtreeHasShareGrantRootForSubject :one
-- A share grant gives no authority to remove its root. A grantee could
-- otherwise remove a separately granted folder by deleting an ancestor.
SELECT EXISTS (
    SELECT 1
    FROM user_grant_bindings sg
    JOIN folders fo
      ON fo.id = sg.resource_id
      AND fo.project_id = sg.project_id
      AND fo.deleted_at IS NULL
    WHERE sg.resource_type = 'folder'
      AND sg.project_id = sqlc.arg('project_id')
      AND sg.user_id = sqlc.arg(subject_id)
      AND path_within(fo.path, sqlc.arg('path')::text)
);

-- name: CountSharedFiles :one
SELECT COUNT(*) FROM (
    SELECT sg.resource_id
    FROM user_grant_bindings sg
    JOIN files f ON f.id = sg.resource_id AND f.deleted_at IS NULL
    JOIN folders fo ON fo.id = f.folder_id AND fo.deleted_at IS NULL
    WHERE sg.resource_type = 'file'
      AND (f.expires_at IS NULL OR f.expires_at > NOW())
      AND sg.user_id = sqlc.arg(subject_id)
    GROUP BY sg.resource_id
) AS shared_files;

-- name: ListSharedFiles :many
WITH grants AS (
    SELECT DISTINCT ON (sg.resource_id) sg.resource_id, rr.slug AS role, rr.display_name AS role_name
    FROM user_grant_bindings sg
    JOIN rbac_roles rr ON rr.id = sg.role_id
    WHERE sg.resource_type = 'file'
      AND sg.user_id = sqlc.arg(subject_id)
    ORDER BY sg.resource_id, rr.rank DESC, rr.display_name, rr.id
)
SELECT g.resource_id, g.role, g.role_name,
       sqlc.embed(f),
       fo.path AS folder_path, fo.project_id, p.slug AS project_slug, p.name AS project_name
FROM grants g
JOIN files f ON f.id = g.resource_id AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > NOW())
JOIN folders fo ON f.folder_id = fo.id AND fo.deleted_at IS NULL
JOIN projects p ON fo.project_id = p.id
ORDER BY f.updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountSharedFolders :one
SELECT COUNT(*) FROM (
    SELECT sg.resource_id
    FROM user_grant_bindings sg
    JOIN folders fo ON fo.id = sg.resource_id AND fo.deleted_at IS NULL
    WHERE sg.resource_type = 'folder'
      AND sg.user_id = sqlc.arg(subject_id)
    GROUP BY sg.resource_id
) AS shared_folders;

-- name: ListSharedFolders :many
WITH grants AS (
    SELECT DISTINCT ON (sg.resource_id) sg.resource_id, rr.slug AS role, rr.display_name AS role_name
    FROM user_grant_bindings sg
    JOIN rbac_roles rr ON rr.id = sg.role_id
    WHERE sg.resource_type = 'folder'
      AND sg.user_id = sqlc.arg(subject_id)
    ORDER BY sg.resource_id, rr.rank DESC, rr.display_name, rr.id
)
SELECT g.resource_id, g.role, g.role_name,
       sqlc.embed(fo),
       p.slug AS project_slug, p.name AS project_name
FROM grants g
JOIN folders fo ON fo.id = g.resource_id AND fo.deleted_at IS NULL
JOIN projects p ON fo.project_id = p.id
ORDER BY fo.updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');
