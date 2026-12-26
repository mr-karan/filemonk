-- Role and permission definitions. Bindings reference roles by role_id.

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

-- name: GetRBACPermissionBySlug :one
SELECT * FROM rbac_permissions WHERE slug = $1;

-- name: CountRBACRoleBindings :one
SELECT (
    (SELECT COUNT(*) FROM project_members pm WHERE pm.role_id = sqlc.arg('target_role_id')) +
    (SELECT COUNT(*) FROM team_project_access tpa WHERE tpa.role_id = sqlc.arg('target_role_id')) +
    (SELECT COUNT(*) FROM share_grants sg WHERE sg.role_id = sqlc.arg('target_role_id'))
)::bigint AS count;

-- name: DeleteLeftoverShareGrantsForRole :exec
-- trash-exempt: A grant on an item in the trash still counts, because a restore brings it back.
-- Releases up to v0.4.0 kept the grants of purged items.
DELETE FROM share_grants sg
WHERE sg.role_id = $1
  AND NOT EXISTS (SELECT 1 FROM files f WHERE sg.resource_type = 'file' AND f.id = sg.resource_id)
  AND NOT EXISTS (SELECT 1 FROM folders fo WHERE sg.resource_type = 'folder' AND fo.id = sg.resource_id);

-- name: ClearRBACRolePermissions :exec
DELETE FROM rbac_role_permissions WHERE role_id = $1;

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

-- name: IsPersonalWorkspace :one
SELECT EXISTS (SELECT 1 FROM personal_workspace_history WHERE project_id = $1)::boolean AS personal;

-- name: ResolveEffectiveAccess :one
-- trash-exempt: The requested folder is resolved by the caller; this query checks whether a binding applies.
-- Returns the union of permissions from every applicable binding. For built-in
-- roles this is equivalent to the strongest role, while preserving support for
-- custom roles with deliberately non-hierarchical permissions.
WITH candidate_roles AS (
    SELECT b.role_id, NULL::text AS share_kind, NULL::text AS share_path
    FROM user_project_bindings b
    WHERE b.project_id = sqlc.arg('project_id') AND b.user_id = sqlc.arg('user_id')

    UNION

    SELECT sg.role_id, sg.resource_type::text, NULL
    FROM user_grant_bindings sg
    WHERE sqlc.narg('resource_id')::uuid IS NOT NULL
      AND sg.project_id = sqlc.arg('project_id')
      AND sg.resource_type::text = sqlc.arg('resource_type')::text
      AND sg.resource_id = sqlc.narg('resource_id')::uuid
      AND sg.user_id = sqlc.arg('user_id')

    UNION

    -- A new folder can reuse a trashed folder's path. A grant on the trashed
    -- folder must never confer access to the new folder.
    SELECT sg.role_id, 'folder', granted.path
    FROM user_grant_bindings sg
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
      AND path_within(requested.path, granted.path)
      AND sg.user_id = sqlc.arg('user_id')
)
SELECT EXISTS (SELECT 1 FROM personal_workspace_history h WHERE h.project_id = sqlc.arg(project_id)) AS personal,
       COUNT(DISTINCT cr.role_id) > 0 AS has_binding,
       COALESCE((
           SELECT rr.slug
           FROM candidate_roles shared
           JOIN rbac_roles rr ON rr.id = shared.role_id
           WHERE shared.share_kind IS NOT NULL
           ORDER BY (shared.share_kind = 'folder') DESC, rr.rank DESC, rr.display_name, rr.id
           LIMIT 1
       ), '')::text AS share_role,
       COALESCE((
           SELECT shared.share_path
           FROM candidate_roles shared
           WHERE shared.share_path IS NOT NULL
           ORDER BY length(shared.share_path)
           LIMIT 1
       ), '')::text AS shared_root_path,
       COALESCE(
           ARRAY_AGG(DISTINCT rp.slug ORDER BY rp.slug)
               FILTER (WHERE rp.slug IS NOT NULL),
           ARRAY[]::varchar[]
       )::text[] AS permission_codes
FROM candidate_roles cr
LEFT JOIN rbac_role_permissions rrp ON rrp.role_id = cr.role_id
LEFT JOIN rbac_permissions rp ON rp.id = rrp.permission_id;

-- name: ResolveEffectiveProjectAccessFor :many
-- Direct and team grants combine the same way here as in ResolveEffectiveAccess.
WITH requested_projects AS (
    SELECT UNNEST(sqlc.arg('project_ids')::uuid[]) AS project_id
), candidate_roles AS (
    SELECT b.project_id, b.role_id
    FROM requested_projects requested
    JOIN user_project_bindings b ON b.project_id = requested.project_id
    WHERE b.user_id = sqlc.arg('user_id')
)
SELECT project.id AS project_id, (project.personal_owner_id IS NOT NULL)::boolean AS personal,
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

-- name: ListDirectGrantTargets :many
SELECT DISTINCT resource_type::text, resource_id
FROM user_grant_bindings
WHERE project_id = $1 AND user_id = $2 AND resource_id = ANY(sqlc.arg(resource_ids)::uuid[]);
