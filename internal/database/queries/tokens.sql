-- name: CreateRefreshToken :one
INSERT INTO refresh_tokens (id, user_id, token_hash, expires_at, family_id)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetRefreshToken :one
SELECT * FROM refresh_tokens
WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > NOW();

-- name: RevokeRefreshToken :one
-- Ends the session even if the token was already replaced.
-- Returns the account whose session ended, or no row if it had already ended.
UPDATE refresh_tokens t SET revoked_at = NOW()
FROM users u
WHERE t.family_id = (
    SELECT presented.family_id FROM refresh_tokens AS presented WHERE presented.token_hash = $1
  ) AND t.revoked_at IS NULL AND u.id = t.user_id
RETURNING u.id, u.email, u.name;

-- name: DeleteRevokedRefreshTokens :exec
DELETE FROM refresh_tokens
WHERE revoked_at IS NOT NULL AND replaced_by IS NULL;

-- name: DeleteExpiredRefreshTokens :execrows
-- Replaying a spent token revokes its family, so tokens in a live family stay
-- for 7 days after they expire. A token's successor stays as long as the token
-- does: deleting it would clear replaced_by, which is how a replay is noticed.
DELETE FROM refresh_tokens
WHERE id IN (
  SELECT rt.id FROM refresh_tokens rt
  WHERE rt.expires_at < NOW()
    AND (
      NOT EXISTS (
        SELECT 1 FROM refresh_tokens live
        WHERE live.family_id = rt.family_id AND live.expires_at > NOW()
      )
      OR (
        rt.expires_at < NOW() - INTERVAL '7 days'
        AND NOT EXISTS (
          SELECT 1 FROM refresh_tokens parent
          WHERE parent.replaced_by = rt.id AND parent.expires_at >= NOW() - INTERVAL '7 days'
        )
      )
    )
  LIMIT sqlc.arg(batch_size)
);

-- name: CreatePAT :one
INSERT INTO personal_access_tokens (id, user_id, name, token_hash, expires_at, project_id, read_only, admin)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetPATByHash :one
SELECT * FROM personal_access_tokens
WHERE token_hash = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());

-- name: GetPATByID :one
SELECT * FROM personal_access_tokens WHERE id = $1;

-- name: RevokePAT :one
UPDATE personal_access_tokens SET revoked_at = NOW()
WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL
RETURNING *;

-- name: UpdatePATLastUsed :exec
UPDATE personal_access_tokens
SET last_used_at = NOW()
WHERE id = $1
  AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '5 minutes');

-- name: ListPATsByUser :many
SELECT sqlc.embed(pat), project.slug AS project_slug
FROM personal_access_tokens pat
LEFT JOIN projects project ON project.id = pat.project_id
WHERE pat.user_id = $1 ORDER BY pat.created_at DESC LIMIT $2 OFFSET $3;

-- name: CountPATsByUser :one
SELECT COUNT(*) FROM personal_access_tokens WHERE user_id = $1;

-- name: RevokeAllRefreshTokensForUser :exec
-- Password recovery must revoke refresh tokens or an existing session
-- can mint another access token after the reset.
UPDATE refresh_tokens SET revoked_at = NOW()
WHERE user_id = $1 AND revoked_at IS NULL;

-- name: UpdateUserLastSignIn :execrows
UPDATE users SET last_sign_in_at = $2 WHERE id = $1 AND deleted_at IS NULL;

-- name: GetRefreshTokenForUpdate :one
SELECT * FROM refresh_tokens WHERE token_hash = $1 FOR UPDATE;

-- name: GetRefreshTokenUser :one
SELECT user_id FROM refresh_tokens WHERE token_hash = $1;

-- name: MarkRefreshTokenReplaced :execrows
UPDATE refresh_tokens
SET revoked_at = NOW(), replaced_by = $2
WHERE id = $1 AND revoked_at IS NULL AND expires_at > NOW();

-- name: RevokeRefreshTokenFamily :exec
UPDATE refresh_tokens SET revoked_at = NOW()
WHERE family_id = $1 AND revoked_at IS NULL;

-- name: RevokeOtherRefreshFamilies :exec
UPDATE refresh_tokens AS target
SET revoked_at = NOW()
WHERE target.user_id = sqlc.arg(user_id) AND target.revoked_at IS NULL
  AND target.family_id IS DISTINCT FROM (
    SELECT current.family_id FROM refresh_tokens AS current
    WHERE current.user_id = sqlc.arg(user_id) AND current.token_hash = sqlc.arg(current_token_hash)
  );
