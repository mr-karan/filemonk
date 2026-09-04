-- name: CreateAuditLog :batchone
INSERT INTO audit_logs (
    id, project_id, project_label, user_id, actor_label,
    action, resource_type, resource_id, ip_address, user_agent, metadata
)
VALUES (
    sqlc.arg('id'), sqlc.narg('project_id'),
    COALESCE(sqlc.narg('project_label')::text, (SELECT p.name FROM projects p WHERE p.id = sqlc.narg('project_id'))),
    sqlc.narg('user_id'),
    COALESCE(sqlc.narg('actor_label')::text, (SELECT u.email FROM users u WHERE u.id = sqlc.narg('user_id'))),
    sqlc.arg('action'), sqlc.narg('resource_type'), sqlc.narg('resource_id'),
    sqlc.narg('ip_address'), sqlc.narg('user_agent'), sqlc.arg('metadata')
)
RETURNING *;

-- name: CountAuditLogs :one
SELECT COUNT(*)
FROM audit_logs a
WHERE (sqlc.narg('project_id')::uuid IS NULL OR a.project_id = sqlc.narg('project_id')::uuid)
  AND (sqlc.narg('action_prefix')::text IS NULL OR a.action LIKE sqlc.narg('action_prefix')::text)
  AND (sqlc.narg('user_id')::uuid IS NULL OR a.user_id = sqlc.narg('user_id')::uuid)
  AND (sqlc.narg('resource_type')::text IS NULL OR a.resource_type = sqlc.narg('resource_type')::text)
  AND (sqlc.narg('resource_id')::uuid IS NULL OR a.resource_id = sqlc.narg('resource_id')::uuid)
  AND (sqlc.narg('from_at')::timestamptz IS NULL OR a.created_at >= sqlc.narg('from_at')::timestamptz)
  AND (sqlc.narg('to_at')::timestamptz IS NULL OR a.created_at < sqlc.narg('to_at')::timestamptz)
  AND (sqlc.narg('actor_label')::text IS NULL OR a.actor_label = sqlc.narg('actor_label')::text)
  AND (sqlc.narg('project_label')::text IS NULL OR a.project_label = sqlc.narg('project_label')::text)
  AND (sqlc.narg('search')::text IS NULL OR (
      a.actor_label ILIKE sqlc.narg('search')::text
      OR a.project_label ILIKE sqlc.narg('search')::text
      OR a.resource_type ILIKE sqlc.narg('search')::text
      OR a.ip_address ILIKE sqlc.narg('search')::text
      OR a.action ILIKE sqlc.narg('search')::text
  ));

-- name: ListAuditLogs :many
SELECT a.id, a.project_id, COALESCE(a.project_label, p.name, '') AS project_label,
       a.user_id, COALESCE(a.actor_label, u.email, '') AS actor_label,
       a.action, COALESCE(a.resource_type, '') AS resource_type, a.resource_id,
       COALESCE(a.ip_address, '') AS ip_address, COALESCE(a.user_agent, '') AS user_agent,
       a.metadata, a.created_at
FROM audit_logs a
LEFT JOIN projects p ON p.id = a.project_id
LEFT JOIN users u ON u.id = a.user_id
WHERE (sqlc.narg('project_id')::uuid IS NULL OR a.project_id = sqlc.narg('project_id')::uuid)
  AND (sqlc.narg('action_prefix')::text IS NULL OR a.action LIKE sqlc.narg('action_prefix')::text)
  AND (sqlc.narg('user_id')::uuid IS NULL OR a.user_id = sqlc.narg('user_id')::uuid)
  AND (sqlc.narg('resource_type')::text IS NULL OR a.resource_type = sqlc.narg('resource_type')::text)
  AND (sqlc.narg('resource_id')::uuid IS NULL OR a.resource_id = sqlc.narg('resource_id')::uuid)
  AND (sqlc.narg('from_at')::timestamptz IS NULL OR a.created_at >= sqlc.narg('from_at')::timestamptz)
  AND (sqlc.narg('to_at')::timestamptz IS NULL OR a.created_at < sqlc.narg('to_at')::timestamptz)
  AND (sqlc.narg('actor_label')::text IS NULL OR a.actor_label = sqlc.narg('actor_label')::text)
  AND (sqlc.narg('project_label')::text IS NULL OR a.project_label = sqlc.narg('project_label')::text)
  AND (sqlc.narg('search')::text IS NULL OR (
      a.actor_label ILIKE sqlc.narg('search')::text
      OR a.project_label ILIKE sqlc.narg('search')::text
      OR a.resource_type ILIKE sqlc.narg('search')::text
      OR a.ip_address ILIKE sqlc.narg('search')::text
      OR a.action ILIKE sqlc.narg('search')::text
  ))
ORDER BY a.created_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAuditLabels :many
SELECT 'actor'::text AS kind, actor_label AS label FROM audit_logs
WHERE actor_label IS NOT NULL AND actor_label <> ''
UNION
SELECT 'project'::text, project_label FROM audit_logs
WHERE project_label IS NOT NULL AND project_label <> ''
ORDER BY 1, 2;

-- name: CreateStorageCredentialAuditLog :exec
INSERT INTO audit_logs (
    id, user_id, actor_label, action, resource_type, ip_address, user_agent, metadata
)
VALUES ($1, $2, $3, $4, 'storage_location', $5, $6, $7);
