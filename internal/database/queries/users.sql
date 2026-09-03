-- name: CreateUser :one
INSERT INTO users (id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject, is_admin, is_service_account)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
          is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at;
-- name: GetUserByOIDC :one
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at
FROM users
WHERE oidc_provider = $1 AND oidc_subject = $2 AND deleted_at IS NULL;

-- name: UpdateUser :one
UPDATE users
SET name = $2, avatar_url = $3, is_admin = $4, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL
RETURNING id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
          is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at;

-- name: UpdateUserPassword :execrows
UPDATE users SET password_hash = $2, updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL;

-- name: GetUsersByIDs :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at
FROM users
WHERE id = ANY($1::uuid[]) AND deleted_at IS NULL;

-- name: ListUsers :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at
FROM users
WHERE is_service_account = FALSE AND deleted_at IS NULL
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;
-- name: ListServiceAccounts :many
SELECT id, email, name, avatar_url, password_hash, oidc_provider, oidc_subject,
       is_admin, is_service_account, created_at, updated_at, last_sign_in_at, deleted_at
FROM users
WHERE is_service_account = TRUE AND deleted_at IS NULL
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;
