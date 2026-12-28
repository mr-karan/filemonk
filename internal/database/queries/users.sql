-- name: CreateUser :one
INSERT INTO users (id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject, is_admin, is_service_account, oidc_issuer,
                   deactivated_at, approval_requested_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
        CASE WHEN sqlc.arg(pending_approval)::boolean THEN statement_timestamp() END,
        CASE WHEN sqlc.arg(pending_approval)::boolean THEN statement_timestamp() END)
RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
          is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications;

-- name: GetUserByOIDCIdentity :one
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE oidc_issuer = $1 AND oidc_subject = $2 AND deleted_at IS NULL;

-- name: ClaimLegacyOIDCIdentity :one
UPDATE users SET oidc_issuer = sqlc.arg(issuer), updated_at = NOW()
WHERE oidc_provider = sqlc.arg(provider) AND oidc_subject = sqlc.arg(subject)
  AND oidc_issuer IS NULL AND deleted_at IS NULL AND deactivated_at IS NULL
RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
          is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications;

-- name: UnlinkUserOIDC :execrows
UPDATE users SET oidc_provider = NULL, oidc_issuer = NULL, oidc_subject = NULL, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL AND oidc_subject IS NOT NULL;

-- name: LockInstanceAdminChanges :exec
SELECT pg_advisory_xact_lock(4272, 0);

-- name: IsLastActiveAdmin :one
SELECT (
    EXISTS (SELECT 1 FROM users u WHERE u.id = sqlc.arg(user_id)::uuid AND u.is_admin AND u.deleted_at IS NULL AND u.deactivated_at IS NULL)
    AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id <> sqlc.arg(user_id)::uuid AND u.is_admin AND u.deleted_at IS NULL AND u.deactivated_at IS NULL)
)::boolean AS is_last_active_admin;

-- name: UpdateUser :one
UPDATE users
SET name = COALESCE(sqlc.narg(name), name), is_admin = COALESCE(sqlc.narg(is_admin), is_admin), updated_at = NOW(),
    storage_quota_bytes = CASE WHEN sqlc.arg(set_storage_quota)::boolean THEN sqlc.narg(storage_quota_bytes) ELSE storage_quota_bytes END,
    personal_quota_bytes = CASE WHEN sqlc.arg(set_personal_quota)::boolean THEN sqlc.narg(personal_quota_bytes) ELSE personal_quota_bytes END
WHERE id = sqlc.arg(id) AND deleted_at IS NULL
RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
          is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications;

-- name: UpdateUserPassword :execrows
UPDATE users u SET password_hash = $2, password_version = password_version + 1, updated_at = NOW()
WHERE u.id = $1 AND u.deleted_at IS NULL AND u.deactivated_at IS NULL;

-- name: GetUsersByIDs :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE id = ANY($1::uuid[]) AND deleted_at IS NULL;

-- name: ListUsers :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE is_service_account = FALSE AND deleted_at IS NULL
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;

-- name: ListServiceAccounts :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE is_service_account = TRUE AND deleted_at IS NULL
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;

-- name: CountServiceAccounts :one
SELECT COUNT(*) FROM users WHERE is_service_account = TRUE AND deleted_at IS NULL;

-- name: GetActiveUserByID :one
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE id = $1 AND deleted_at IS NULL;

-- name: GetActiveUserByEmail :one
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at, password_version, oidc_issuer, deactivated_at, storage_quota_bytes, personal_quota_bytes, approval_requested_at, email_notifications
FROM users
WHERE lower(email) = lower($1) AND deleted_at IS NULL;

-- name: CountUsersMatching :one
SELECT COUNT(*)
FROM users u JOIN user_account_status st ON st.user_id = u.id
WHERE (sqlc.arg(pattern)::text = '' OR u.email ILIKE sqlc.arg(pattern)::text OR u.name ILIKE sqlc.arg(pattern)::text)
  AND (sqlc.arg(status)::text = '' OR st.status = sqlc.arg(status)::text)
  AND NOT (sqlc.arg(exclude_pending)::boolean AND st.status = 'pending')
  AND (sqlc.arg(kind)::text = ''
       OR sqlc.arg(kind)::text = CASE WHEN u.is_admin THEN 'admin' WHEN u.is_service_account THEN 'service' ELSE 'member' END);

-- name: ListUsersMatching :many
SELECT sqlc.embed(u)
FROM users u JOIN user_account_status st ON st.user_id = u.id
WHERE (sqlc.arg(pattern)::text = '' OR u.email ILIKE sqlc.arg(pattern)::text OR u.name ILIKE sqlc.arg(pattern)::text)
  AND (sqlc.arg(status)::text = '' OR st.status = sqlc.arg(status)::text)
  AND NOT (sqlc.arg(exclude_pending)::boolean AND st.status = 'pending')
  AND (sqlc.arg(kind)::text = ''
       OR sqlc.arg(kind)::text = CASE WHEN u.is_admin THEN 'admin' WHEN u.is_service_account THEN 'service' ELSE 'member' END)
ORDER BY u.email
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: CountUsersByStatus :many
SELECT status, COUNT(*) AS total FROM user_account_status GROUP BY status;

-- name: CountPendingApprovals :one
SELECT COUNT(*) FROM users WHERE approval_requested_at IS NOT NULL AND deleted_at IS NULL;

-- name: ListAdminEmails :many
-- An administrator who has never signed in may not be at that address yet.
SELECT u.email
FROM users u JOIN user_account_status st ON st.user_id = u.id
WHERE u.is_admin AND NOT u.is_service_account AND st.status = 'active'
ORDER BY u.email;

-- name: ListMailableAdmins :many
SELECT *
FROM users
WHERE deleted_at IS NULL
  AND deactivated_at IS NULL AND is_admin AND NOT is_service_account AND password_hash <> ''
ORDER BY email;

-- name: LinkUserOIDC :execrows
UPDATE users
SET oidc_provider = $2, oidc_issuer = $3, oidc_subject = $4, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL
  AND NOT is_service_account AND oidc_subject IS NULL AND deactivated_at IS NULL;

-- name: LockActiveUser :one
SELECT password_version FROM users WHERE id = $1 AND deleted_at IS NULL AND deactivated_at IS NULL FOR UPDATE;

-- name: LockActiveUserPassword :one
SELECT password_hash FROM users WHERE id = $1 AND deleted_at IS NULL AND deactivated_at IS NULL FOR UPDATE;

-- name: ClearDeletedUserAttribution :exec
-- Tree attribution is cleared under each project's advisory lock to avoid
-- interleaving with restores and relocations.
WITH
cleared_audit_actor AS (UPDATE audit_logs SET user_id = NULL WHERE user_id = $1 RETURNING 1),
cleared_settings_actor AS (UPDATE settings SET updated_by = NULL WHERE updated_by = $1 RETURNING 1),
cleared_invite_actor AS (UPDATE user_invites SET created_by = NULL WHERE created_by = $1 RETURNING 1),
cleared_storage_actor AS (UPDATE storage_locations SET created_by = NULL WHERE created_by = $1 RETURNING 1),
cleared_credentials_actor AS (UPDATE storage_credentials SET updated_by = NULL WHERE updated_by = $1 RETURNING 1)
UPDATE smtp_config SET updated_by = NULL WHERE smtp_config.updated_by = $1;

-- name: ProjectsWithUserEntryAttribution :many
-- trash-exempt: User deletion finds attribution in live files, live folders, and trash.
SELECT DISTINCT project_id FROM (
    SELECT fo.project_id
    FROM files f JOIN folders fo ON fo.id = f.folder_id
    WHERE f.deleted_by = $1
    UNION
    SELECT project_id FROM folders WHERE deleted_by = $1
) AS owning
ORDER BY project_id;

-- name: ClearUserEntryAttributionForProject :exec
-- trash-exempt: User deletion clears attribution from live entries and trash.
-- The caller holds the project advisory lock here, the same lock restore uses.
WITH cleared_files AS (
    UPDATE files f SET deleted_by = NULL
    WHERE f.deleted_by = $1
      AND f.folder_id IN (SELECT id FROM folders WHERE project_id = $2)
    RETURNING 1
)
UPDATE folders fo SET deleted_by = NULL WHERE fo.deleted_by = $1 AND fo.project_id = $2;

-- name: SoftDeleteUser :execrows
WITH
removed_project_access AS (DELETE FROM project_members WHERE user_id = $1 RETURNING 1),
removed_group_access AS (DELETE FROM group_members WHERE user_id = $1 RETURNING 1),
removed_share_grants AS (
  DELETE FROM share_grants WHERE (subject_type = 'user' AND subject_id = $1) OR created_by = $1 RETURNING 1
),
removed_share_links AS (DELETE FROM share_links WHERE created_by = $1 RETURNING 1),
removed_refresh_tokens AS (DELETE FROM refresh_tokens WHERE user_id = $1 RETURNING 1),
removed_access_tokens AS (DELETE FROM personal_access_tokens WHERE user_id = $1 RETURNING 1),
removed_connected_apps AS (DELETE FROM oauth_connections WHERE user_id = $1 RETURNING 1),
removed_invites AS (DELETE FROM user_invites WHERE user_id = $1 RETURNING 1),
removed_folder_watches AS (DELETE FROM folder_watches WHERE user_id = $1 RETURNING 1)
UPDATE users
SET email = 'deleted+' || id::text || '@filemonk.invalid', name = 'Deleted user', avatar_url = NULL,
    password_hash = '', oidc_provider = NULL, oidc_issuer = NULL, oidc_subject = NULL, is_admin = FALSE,
    approval_requested_at = NULL,
    deleted_at = NOW(), last_sign_in_at = NULL, updated_at = NOW()
WHERE users.id = $1 AND users.deleted_at IS NULL;

-- name: ExpireOutstandingInvitesForPurpose :exec
UPDATE user_invites SET expires_at = NOW()
WHERE user_id = $1 AND purpose = $2 AND redeemed_at IS NULL AND expires_at > NOW();

-- name: CreateUserInvite :one
INSERT INTO user_invites (user_id, token_hash, created_by, expires_at, purpose)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, expires_at, created_at;

-- name: IsUserInviteRedeemable :one
SELECT EXISTS (
  SELECT 1 FROM user_invites ui
  JOIN users u ON u.id = ui.user_id
  WHERE ui.token_hash = $1 AND ui.redeemed_at IS NULL AND ui.expires_at > NOW()
    AND u.deleted_at IS NULL AND u.deactivated_at IS NULL
);

-- name: LockUserForInviteRedemption :one
SELECT ui.user_id
FROM user_invites ui
JOIN users u ON u.id = ui.user_id
WHERE ui.token_hash = $1 AND ui.redeemed_at IS NULL AND ui.expires_at > NOW()
  AND u.deleted_at IS NULL AND u.deactivated_at IS NULL
FOR UPDATE OF u;

-- name: RedeemUserInvite :one
UPDATE user_invites SET redeemed_at = NOW()
WHERE token_hash = $1 AND user_id = $2 AND redeemed_at IS NULL AND expires_at > NOW()
RETURNING id, purpose;

-- name: ExpireOtherOutstandingInvites :exec
UPDATE user_invites SET expires_at = NOW()
WHERE user_id = $1 AND id <> $2 AND redeemed_at IS NULL AND expires_at > NOW();

-- name: SetUserActivation :one
UPDATE users SET deactivated_at = CASE WHEN sqlc.arg(active)::boolean THEN NULL
    ELSE COALESCE(deactivated_at, statement_timestamp()) END,
    approval_requested_at = NULL
WHERE id = sqlc.arg(id) AND deleted_at IS NULL AND NOT is_service_account
RETURNING *;

-- name: LockUserForDeletion :one
SELECT id FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: ApproveUser :one
UPDATE users SET deactivated_at = NULL, approval_requested_at = NULL, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL AND approval_requested_at IS NOT NULL
RETURNING *;
