-- name: CreateAuditLog :batchone
-- NOW() is when the transaction began, before it waited for a project's lock.
INSERT INTO audit_logs (
    id, project_id, project_label, user_id, actor_label,
    action, resource_type, resource_id, ip_address, user_agent, metadata, created_at
)
VALUES (
    sqlc.arg('id'), sqlc.narg('project_id'),
    COALESCE(sqlc.narg('project_label')::text, (SELECT p.name FROM projects p WHERE p.id = sqlc.narg('project_id'))),
    sqlc.narg('user_id'),
    COALESCE(sqlc.narg('actor_label')::text, (SELECT u.email FROM users u WHERE u.id = sqlc.narg('user_id'))),
    sqlc.arg('action'), sqlc.narg('resource_type'), sqlc.narg('resource_id'),
    sqlc.narg('ip_address'), sqlc.narg('user_agent'), sqlc.arg('metadata'), clock_timestamp()
)
RETURNING *;

-- name: CountAuditLogs :one
SELECT COUNT(*)
FROM filtered_audit_logs(
    sqlc.narg('project_id')::uuid,
    sqlc.narg('action_prefix')::text,
    sqlc.narg('user_id')::uuid,
    sqlc.narg('resource_type')::text,
    sqlc.narg('resource_id')::uuid,
    sqlc.narg('from_at')::timestamptz,
    sqlc.narg('to_at')::timestamptz,
    sqlc.narg('actor_label')::text,
    sqlc.narg('project_label')::text,
    sqlc.narg('search')::text
);

-- name: ListAuditLogs :many
SELECT a.id, a.project_id, COALESCE(a.project_label, p.name, '') AS project_label,
       a.user_id, COALESCE(a.actor_label, u.email, '') AS actor_label,
       a.action, COALESCE(a.resource_type, '') AS resource_type, a.resource_id,
       COALESCE(a.ip_address, '') AS ip_address, COALESCE(a.user_agent, '') AS user_agent,
       CASE WHEN privacy.project_id IS NULL THEN a.metadata END::jsonb AS metadata, a.created_at,
       (privacy.project_id IS NOT NULL)::boolean AS personal_redacted,
       COALESCE(u.name, '') AS actor_name, COALESCE(u.email, '') AS actor_email,
       COALESCE(CASE WHEN privacy.project_id IS NULL THEN p.slug END, '')::text AS project_slug,
       COALESCE(CASE WHEN privacy.project_id IS NULL THEN COALESCE(CASE WHEN file_folder.id IS NOT NULL THEN f.name END, resource_folder.name, subject.name, p_resource.name) END, '')::text AS current_resource_name,
       COALESCE(CASE WHEN privacy.project_id IS NULL THEN COALESCE(rtrim(file_folder.path, '/') || '/' || f.name, resource_folder.path) END, '')::text AS current_resource_path,
       COALESCE(CASE WHEN privacy.project_id IS NULL THEN COALESCE(resource_folder.id::text, file_folder.id::text) END, '')::text AS location_id
FROM (SELECT * FROM filtered_audit_logs(
    sqlc.narg('project_id')::uuid,
    sqlc.narg('action_prefix')::text,
    sqlc.narg('user_id')::uuid,
    sqlc.narg('resource_type')::text,
    sqlc.narg('resource_id')::uuid,
    sqlc.narg('from_at')::timestamptz,
    sqlc.narg('to_at')::timestamptz,
    sqlc.narg('actor_label')::text,
    sqlc.narg('project_label')::text,
    sqlc.narg('search')::text
)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset')) a
LEFT JOIN personal_workspace_history privacy ON privacy.project_id = a.project_id AND sqlc.arg(redact_personal)::boolean
LEFT JOIN projects p ON p.id = a.project_id
LEFT JOIN users u ON u.id = a.user_id AND u.deleted_at IS NULL
LEFT JOIN users subject ON a.resource_type IN ('user', 'member') AND subject.id = a.resource_id AND subject.deleted_at IS NULL
LEFT JOIN projects p_resource ON a.resource_type = 'project' AND p_resource.id = a.resource_id
    AND (a.project_id IS NULL OR p_resource.id = p.id)
LEFT JOIN folders resource_folder ON a.resource_type = 'folder' AND resource_folder.id = a.resource_id
    AND resource_folder.project_id = p.id AND resource_folder.deleted_at IS NULL
LEFT JOIN files f ON a.resource_type = 'file' AND f.id = a.resource_id AND f.deleted_at IS NULL
    AND (f.expires_at IS NULL OR f.expires_at > now())
LEFT JOIN folders file_folder ON file_folder.id = f.folder_id AND file_folder.project_id = p.id
    AND file_folder.deleted_at IS NULL
ORDER BY a.created_at DESC, a.id DESC;

-- name: ListAuditLabels :many
SELECT 'actor'::text AS kind, actor_label AS label FROM audit_logs
WHERE actor_label IS NOT NULL AND actor_label <> ''
UNION
SELECT 'project'::text, project_label FROM audit_logs
WHERE project_label IS NOT NULL AND project_label <> ''
ORDER BY 1, 2;
