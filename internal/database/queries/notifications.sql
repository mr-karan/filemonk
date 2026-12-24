-- name: SetEmailNotifications :execrows
UPDATE users SET email_notifications = $2
WHERE id = $1 AND deleted_at IS NULL AND deactivated_at IS NULL AND NOT is_service_account;

-- name: AccountEmail :one
SELECT email FROM mail_recipients WHERE id = $1;

-- name: CredentialEmail :one
SELECT u.email FROM user_invites i JOIN users u ON u.id = i.user_id
WHERE i.token_hash = $1 AND i.redeemed_at IS NULL AND i.expires_at > now()
  AND u.deleted_at IS NULL AND u.deactivated_at IS NULL AND NOT u.is_service_account;

-- name: ApprovalEmail :one
SELECT a.email AS recipient, u.name, u.email
FROM mail_recipients a JOIN users u ON u.id = sqlc.arg(applicant)
WHERE a.email = sqlc.arg(recipient) AND a.is_admin AND a.id <> u.id
  AND u.approval_requested_at IS NOT NULL AND u.deleted_at IS NULL;

-- name: MembershipEmail :one
SELECT u.email, p.name AS project, p.slug, r.display_name AS role
FROM project_members m
JOIN mail_recipients u ON u.id = m.user_id AND u.email_notifications
JOIN projects p ON p.id = m.project_id AND p.personal_owner_id IS NULL
JOIN rbac_roles r ON r.id = m.role_id
WHERE m.project_id = $1 AND m.user_id = $2 AND m.created_at = $3
  AND EXISTS (SELECT 1 FROM rbac_role_permissions rp JOIN rbac_permissions perm ON perm.id = rp.permission_id
              WHERE rp.role_id = r.id AND perm.slug = 'project.read');

-- name: ShareEmail :one
SELECT u.email, p.name AS project, g.resource_type::text AS kind, g.resource_id,
       COALESCE(f.name, fo.name)::text AS item
FROM share_grants g
JOIN mail_recipients u ON u.id = g.subject_id AND u.email_notifications
JOIN projects p ON p.id = g.project_id
LEFT JOIN files f ON g.resource_type = 'file' AND f.id = g.resource_id
    AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > now())
JOIN folders fo ON fo.id = CASE WHEN g.resource_type = 'folder' THEN g.resource_id ELSE f.folder_id END
    AND fo.project_id = p.id AND fo.deleted_at IS NULL
WHERE g.id = $1 AND g.subject_type = 'user' AND g.subject_id <> g.created_by
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = g.project_id AND NOT s.available)
  AND EXISTS (SELECT 1 FROM rbac_role_permissions rp JOIN rbac_permissions perm ON perm.id = rp.permission_id
              WHERE rp.role_id = g.role_id AND perm.slug = g.resource_type::text || '.read');

-- name: RecordFileDrop :exec
INSERT INTO file_drop_notifications AS d (link_id, file_count, file_ids, last_upload_at)
VALUES (sqlc.arg(link_id), 1, ARRAY[sqlc.arg(file_id)::uuid], now())
ON CONFLICT (link_id) DO UPDATE SET file_count = d.file_count + 1,
    file_ids = CASE WHEN cardinality(d.file_ids) < 10 THEN d.file_ids || EXCLUDED.file_ids ELSE d.file_ids END,
    last_upload_at = greatest(d.last_upload_at, EXCLUDED.last_upload_at);

-- name: ClaimFileDrops :many
WITH due AS (
    SELECT link_id, file_count, file_ids FROM file_drop_notifications
    WHERE file_count > 0 AND last_upload_at <= now() - interval '10 minutes'
      AND (notified_at IS NULL OR notified_at <= now() - interval '1 hour')
    ORDER BY last_upload_at LIMIT 50 FOR UPDATE SKIP LOCKED
)
UPDATE file_drop_notifications d SET notified_at = now(), file_count = 0, file_ids = '{}'
FROM due WHERE d.link_id = due.link_id
RETURNING d.link_id, due.file_count, due.file_ids;

-- name: FileDropEmail :one
SELECT u.email, p.name AS project, p.slug, fo.id AS folder_id, fo.name AS folder,
       ARRAY(SELECT f.name FROM files f WHERE f.id = ANY(sqlc.arg(file_ids)::uuid[])
             AND f.folder_id = fo.id AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > now())
             ORDER BY f.created_at, f.id)::text[] AS names
FROM share_links l
JOIN mail_recipients u ON u.id = l.created_by AND u.email_notifications
JOIN folders fo ON fo.id = l.resource_id AND fo.deleted_at IS NULL AND fo.project_id = l.project_id
JOIN projects p ON p.id = fo.project_id
WHERE l.id = $1 AND l.is_active AND l.allow_upload AND l.resource_type = 'folder'
  AND (l.expires_at IS NULL OR l.expires_at > now())
  AND ((u.is_admin AND p.personal_owner_id IS NULL) OR (
      SELECT count(DISTINCT perm.slug) FROM user_project_bindings b
      JOIN rbac_role_permissions rp ON rp.role_id = b.role_id
      JOIN rbac_permissions perm ON perm.id = rp.permission_id
      WHERE b.user_id = u.id AND b.project_id = p.id AND perm.slug IN ('project.read','folder.read','file.read')
  ) = 3);

-- name: ClaimExpiringTokens :many
UPDATE personal_access_tokens SET expiry_notified = true
WHERE id IN (
    SELECT t.id FROM personal_access_tokens t
    WHERE NOT t.expiry_notified AND t.revoked_at IS NULL
      AND t.expires_at > now() AND t.expires_at <= now() + interval '7 days'
      -- A warning about a token made to be short-lived is noise.
      AND t.expires_at > t.created_at + interval '14 days'
    ORDER BY t.expires_at LIMIT 50 FOR UPDATE SKIP LOCKED
)
RETURNING id;

-- name: TokenRecipients :many
SELECT a.id FROM personal_access_tokens t JOIN users owner ON owner.id = t.user_id
JOIN mail_recipients a ON CASE WHEN owner.is_service_account THEN a.is_admin ELSE a.id = owner.id END
WHERE t.id = $1 AND a.email_notifications;

-- name: TokenEmail :one
SELECT a.email, t.name, t.expires_at, owner.name AS account, owner.is_service_account, t.user_id
FROM personal_access_tokens t JOIN users owner ON owner.id = t.user_id
JOIN mail_recipients a ON CASE WHEN owner.is_service_account THEN a.is_admin ELSE a.id = owner.id END
WHERE t.id = sqlc.arg(token_id) AND a.id = sqlc.arg(recipient_id) AND a.email_notifications AND t.revoked_at IS NULL AND t.expires_at > now()
  AND owner.deleted_at IS NULL AND owner.deactivated_at IS NULL;

-- name: ClaimStorageWarnings :many
WITH usage AS MATERIALIZED (
    SELECT p.id, p.storage_notified, l.storage_quota_bytes AS quota,
           CASE WHEN l.storage_quota_bytes > 0 THEN project_storage_used(p.id) ELSE 0 END AS used
    FROM projects p CROSS JOIN LATERAL project_limits(p.id) AS l(storage_quota_bytes, max_bytes, ttl)
), changes AS (
    SELECT id, storage_notified,
           COALESCE(quota > 0 AND used >= quota * 0.9, false) AS high
    FROM usage
    WHERE storage_notified IS NULL OR
          (NOT storage_notified AND quota > 0 AND used >= quota * 0.9) OR
          (storage_notified AND (quota IS NULL OR quota <= 0 OR used < quota * 0.8))
    ORDER BY id LIMIT 50
), claimed AS (
    UPDATE projects p SET storage_notified = c.high FROM changes c
    WHERE p.id = c.id AND p.storage_notified IS NOT DISTINCT FROM c.storage_notified
    RETURNING p.id, c.storage_notified AS previous
)
SELECT id FROM claimed WHERE previous IS FALSE;

-- name: StorageRecipients :many
SELECT DISTINCT b.user_id FROM user_project_bindings b JOIN rbac_roles r ON r.id = b.role_id
WHERE b.project_id = $1 AND r.slug = 'admin';

-- name: StorageEmail :one
SELECT a.email, p.slug, p.name FROM projects p
JOIN user_project_bindings b ON b.project_id = p.id
JOIN rbac_roles r ON r.id = b.role_id AND r.slug = 'admin'
JOIN mail_recipients a ON a.id = b.user_id AND a.email_notifications
CROSS JOIN LATERAL project_limits(p.id) AS l(storage_quota_bytes, max_bytes, ttl)
WHERE p.id = sqlc.arg(project_id) AND a.id = sqlc.arg(recipient_id) AND l.storage_quota_bytes > 0
  AND project_storage_used(p.id) >= l.storage_quota_bytes * 0.9;
