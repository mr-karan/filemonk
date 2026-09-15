-- Normalized role and permission definitions. The legacy role enum remains on
-- binding tables during the compatibility period, while role_id is the
-- normalized foreign-key path used by new authorization code.

-- name: ListRBACRoles :many
SELECT sqlc.embed(rr),
       COALESCE(
           ARRAY_AGG(permission.slug ORDER BY permission.slug)
               FILTER (WHERE permission.slug IS NOT NULL),
           ARRAY[]::varchar[]
       )::text[] AS permissions
FROM rbac_roles rr
LEFT JOIN rbac_role_permissions role_permission ON role_permission.role_id = rr.id
LEFT JOIN rbac_permissions permission ON permission.id = role_permission.permission_id
GROUP BY rr.id
ORDER BY rr.scope, rr.is_builtin DESC, rr.rank, rr.display_name, rr.id;

-- name: GetRBACRoleByID :one
SELECT * FROM rbac_roles WHERE id = $1;

-- name: GetRBACRoleByScopeAndSlug :one
SELECT * FROM rbac_roles WHERE scope = $1 AND slug = $2;

-- name: CreateRBACRole :one
INSERT INTO rbac_roles (
    id, slug, scope, display_name, description, rank, is_builtin
)
VALUES ($1, $2, $3, $4, $5, $6, FALSE)
RETURNING *;

-- name: UpdateRBACRole :one
UPDATE rbac_roles
SET slug = $2,
    display_name = $3,
    description = $4,
    updated_at = NOW()
WHERE id = $1 AND is_builtin = FALSE
RETURNING *;

-- name: DeleteRBACRole :execrows
DELETE FROM rbac_roles
WHERE id = $1 AND is_builtin = FALSE;

-- name: ListRBACPermissions :many
SELECT * FROM rbac_permissions
ORDER BY slug;

-- name: ListRBACPermissionsForScope :many
SELECT rp.*
FROM rbac_permissions rp
JOIN rbac_permission_scopes rps ON rps.permission_id = rp.id
WHERE rps.scope = $1
ORDER BY rp.slug;

-- name: GetRBACPermissionBySlug :one
SELECT * FROM rbac_permissions WHERE slug = $1;

-- name: CountRBACRoleBindings :one
SELECT (
    (SELECT COUNT(*) FROM project_members pm WHERE pm.role_id = sqlc.arg('target_role_id')) +
    (SELECT COUNT(*) FROM team_project_access tpa WHERE tpa.role_id = sqlc.arg('target_role_id')) +
    (SELECT COUNT(*) FROM share_grants sg WHERE sg.role_id = sqlc.arg('target_role_id'))
)::bigint AS count;

-- name: ClearRBACRolePermissions :exec
DELETE FROM rbac_role_permissions WHERE role_id = $1;

-- name: ListRBACRolePermissions :many
SELECT rp.*
FROM rbac_permissions rp
JOIN rbac_role_permissions rrp ON rrp.permission_id = rp.id
WHERE rrp.role_id = $1
ORDER BY rp.slug;

-- name: ListRBACRolePermissionSlugs :many
SELECT rp.slug
FROM rbac_permissions rp
JOIN rbac_role_permissions rrp ON rrp.permission_id = rp.id
WHERE rrp.role_id = $1
ORDER BY rp.slug;

-- name: AddRBACRolePermission :exec
INSERT INTO rbac_role_permissions (role_id, permission_id)
VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: RemoveRBACRolePermission :exec
DELETE FROM rbac_role_permissions
WHERE role_id = $1 AND permission_id = $2;

-- name: ResolveEffectiveAccess :one
-- Returns the union of permissions from every applicable binding. For built-in
-- roles this is equivalent to the strongest role, while preserving support for
-- custom roles with deliberately non-hierarchical permissions.
WITH candidate_roles AS (
    -- Project owners are implicit admins, matching existing authorization.
    SELECT rr.id AS role_id
    FROM projects p
    JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
    WHERE p.id = sqlc.arg('project_id')
      AND p.owner_id = sqlc.arg('user_id')

    UNION

    SELECT pm.role_id
    FROM project_members pm
    WHERE pm.project_id = sqlc.arg('project_id')
      AND pm.user_id = sqlc.arg('user_id')

    UNION

    SELECT tpa.role_id
    FROM team_project_access tpa
    JOIN group_members gm ON gm.group_id = tpa.group_id
    WHERE tpa.project_id = sqlc.arg('project_id')
      AND gm.user_id = sqlc.arg('user_id')

    UNION

    -- Exact grants apply to the requested resource.
    SELECT sg.role_id
    FROM share_grants sg
    WHERE sqlc.narg('resource_id')::uuid IS NOT NULL
      AND sg.project_id = sqlc.arg('project_id')
      AND sg.resource_type::text = sqlc.arg('resource_type')::text
      AND sg.resource_id = sqlc.narg('resource_id')::uuid
      AND (
          (sg.subject_type = 'user' AND sg.subject_id = sqlc.arg('user_id'))
          OR EXISTS (
              SELECT 1 FROM group_members gm
              WHERE sg.subject_type = 'group'
                AND gm.group_id = sg.subject_id
                AND gm.user_id = sqlc.arg('user_id')
          )
      )

    UNION

    -- Folder grants inherit to descendants of the requested file or folder.
    --
    -- The granted folder must still be live. Trashing keeps a folder's path, and
    -- the unique index over paths covers only live rows, so a trashed folder's
    -- path can be taken by a new one. Without this filter a grant on a trashed
    -- folder kept matching whatever later occupied its path, handing the grantee
    -- authority over a subtree nobody had shared with them.
    SELECT sg.role_id
    FROM share_grants sg
    JOIN folders granted ON granted.id = sg.resource_id
                        AND granted.project_id = sg.project_id
                        AND granted.deleted_at IS NULL
    JOIN LATERAL (
        SELECT f.folder_id
        FROM files f
        WHERE sqlc.arg('resource_type')::text = 'file'
          AND f.id = sqlc.narg('resource_id')::uuid
          AND f.folder_id IN (SELECT id FROM folders WHERE project_id = sqlc.arg('project_id'))
          AND f.deleted_at IS NULL
        UNION ALL
        SELECT f.id
        FROM folders f
        WHERE sqlc.arg('resource_type')::text = 'folder'
          AND f.id = sqlc.narg('resource_id')::uuid
          AND f.project_id = sqlc.arg('project_id')
          AND f.deleted_at IS NULL
    ) target ON TRUE
    JOIN folders requested ON requested.id = target.folder_id
    WHERE sqlc.narg('resource_id')::uuid IS NOT NULL
      AND sg.project_id = sqlc.arg('project_id')
      AND sg.resource_type = 'folder'
      AND (
          granted.path = '/'
          OR requested.path = granted.path
          OR requested.path LIKE replace(replace(replace(granted.path, '\', '\\'), '%', '\%'), '_', '\_') || '/%' ESCAPE '\'
      )
      AND (
          (sg.subject_type = 'user' AND sg.subject_id = sqlc.arg('user_id'))
          OR EXISTS (
              SELECT 1 FROM group_members gm
              WHERE sg.subject_type = 'group'
                AND gm.group_id = sg.subject_id
                AND gm.user_id = sqlc.arg('user_id')
          )
      )
)
SELECT COUNT(DISTINCT cr.role_id) > 0 AS has_binding,
       COALESCE(
           ARRAY_AGG(DISTINCT rp.slug ORDER BY rp.slug)
               FILTER (WHERE rp.slug IS NOT NULL),
           ARRAY[]::varchar[]
       )::text[] AS permission_codes
FROM candidate_roles cr
LEFT JOIN rbac_role_permissions rrp ON rrp.role_id = cr.role_id
LEFT JOIN rbac_permissions rp ON rp.id = rrp.permission_id;

-- name: ResolveEffectiveProjectAccessFor :many
-- Resolve a project listing in one round trip. Role permissions are unioned,
-- matching ResolveEffectiveAccess when direct and team grants overlap.
WITH requested_projects AS (
    SELECT UNNEST(sqlc.arg('project_ids')::uuid[]) AS project_id
), candidate_roles AS (
    SELECT requested.project_id, rr.id AS role_id
    FROM requested_projects requested
    JOIN projects p ON p.id = requested.project_id
    JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
    WHERE p.owner_id = sqlc.arg('user_id')

    UNION

    SELECT requested.project_id, pm.role_id
    FROM requested_projects requested
    JOIN project_members pm ON pm.project_id = requested.project_id
    WHERE pm.user_id = sqlc.arg('user_id')

    UNION

    SELECT requested.project_id, tpa.role_id
    FROM requested_projects requested
    JOIN team_project_access tpa ON tpa.project_id = requested.project_id
    JOIN group_members gm ON gm.group_id = tpa.group_id
    WHERE gm.user_id = sqlc.arg('user_id')
)
SELECT project.id AS project_id,
       COUNT(DISTINCT candidate.role_id) > 0 AS has_binding,
       COALESCE(
           ARRAY_AGG(DISTINCT permission.slug ORDER BY permission.slug)
               FILTER (WHERE permission.slug IS NOT NULL),
           ARRAY[]::varchar[]
       )::text[] AS permission_codes
FROM requested_projects requested
JOIN projects project ON project.id = requested.project_id
LEFT JOIN candidate_roles candidate ON candidate.project_id = requested.project_id
LEFT JOIN rbac_role_permissions role_permission ON role_permission.role_id = candidate.role_id
LEFT JOIN rbac_permissions permission ON permission.id = role_permission.permission_id
GROUP BY project.id;
