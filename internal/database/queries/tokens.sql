-- name: CreateRefreshToken :one
INSERT INTO refresh_tokens (id, user_id, token_hash, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetRefreshToken :one
SELECT * FROM refresh_tokens
WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > NOW();

-- name: RevokeRefreshToken :exec
UPDATE refresh_tokens SET revoked_at = NOW() WHERE token_hash = $1;
-- name: CleanupExpiredRefreshTokens :exec
DELETE FROM refresh_tokens WHERE expires_at < NOW() OR revoked_at IS NOT NULL;

-- name: CreatePAT :one
INSERT INTO personal_access_tokens (id, user_id, name, token_hash, expires_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetPATByHash :one
SELECT * FROM personal_access_tokens
WHERE token_hash = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());

-- name: GetPATByID :one
SELECT * FROM personal_access_tokens WHERE id = $1;

-- name: RevokePAT :exec
UPDATE personal_access_tokens SET revoked_at = NOW() WHERE id = $1;

-- name: UpdatePATLastUsed :exec
UPDATE personal_access_tokens
SET last_used_at = NOW()
WHERE id = $1
  AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '5 minutes');

-- name: ListPATsByUser :many
SELECT * FROM personal_access_tokens WHERE user_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3;

-- name: CountPATsByUser :one
SELECT COUNT(*) FROM personal_access_tokens WHERE user_id = $1 AND revoked_at IS NULL;

-- name: RevokeAllRefreshTokensForUser :exec
-- Every live session for one account, ended at once.
--
-- Setting a password from a token means the person either just arrived or just
-- lost control of the account. In the second case the point of the reset is to
-- evict whoever is already in, and leaving their refresh token alive defeats
-- it — they simply mint a new access token and carry on.
UPDATE refresh_tokens SET revoked_at = NOW()
WHERE user_id = $1 AND revoked_at IS NULL;
