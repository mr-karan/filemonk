-- name: CreateOAuthConnection :one
INSERT INTO oauth_connections (id, user_id, client_id, client_name, project_id, read_only)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: CreateOAuthToken :exec
INSERT INTO oauth_tokens (id, connection_id, kind, token_hash, redirect_uri, code_challenge, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, NOW() + sqlc.arg(lifetime)::interval);

-- name: GetOAuthConnectionByAccessToken :one
SELECT c.* FROM oauth_connections c
JOIN oauth_tokens t ON t.connection_id = c.id
WHERE t.token_hash = $1 AND t.kind = 'access' AND t.expires_at > NOW() AND c.revoked_at IS NULL;

-- name: GetLiveOAuthConnection :one
SELECT * FROM oauth_connections WHERE id = $1 AND revoked_at IS NULL;

-- name: GetOAuthTokenUser :one
SELECT c.user_id FROM oauth_tokens t
JOIN oauth_connections c ON c.id = t.connection_id
WHERE t.token_hash = $1 AND t.kind = $2;

-- name: LockOAuthToken :one
-- Lock the account first. That is what lets a token work only once, because this
-- statement then sees the last use. Deleting a project or a connection locks the
-- connection before its tokens, so this must not lock the token first.
SELECT sqlc.embed(t), sqlc.embed(c),
    (t.expires_at <= NOW())::boolean AS expired
FROM oauth_tokens t
JOIN oauth_connections c ON c.id = t.connection_id
WHERE t.token_hash = $1 AND t.kind = $2
FOR UPDATE OF c;

-- name: SpendOAuthToken :exec
UPDATE oauth_tokens SET used_at = NOW() WHERE id = $1;

-- name: EndOAuthConnection :one
UPDATE oauth_connections SET revoked_at = NOW()
WHERE id = $1 AND revoked_at IS NULL
RETURNING *;

-- name: DisconnectOAuthConnection :one
UPDATE oauth_connections SET revoked_at = NOW()
WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL
RETURNING *;

-- name: DisconnectUserOAuthConnections :many
UPDATE oauth_connections SET revoked_at = NOW()
WHERE user_id = $1 AND revoked_at IS NULL
RETURNING *;

-- name: ListOAuthConnections :many
-- An app that never fetched its tokens, or let them expire, has no access left.
SELECT sqlc.embed(c), p.slug AS project_slug
FROM oauth_connections c
LEFT JOIN projects p ON p.id = c.project_id
WHERE c.user_id = $1 AND c.revoked_at IS NULL AND EXISTS (
    SELECT 1 FROM oauth_tokens t
    WHERE t.connection_id = c.id AND t.kind <> 'code' AND t.used_at IS NULL AND t.expires_at > NOW()
)
ORDER BY c.created_at DESC, c.id
LIMIT $2;

-- name: UpdateOAuthConnectionLastUsed :exec
UPDATE oauth_connections SET last_used_at = NOW()
WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '5 minutes');

-- name: DeleteExpiredOAuthTokens :exec
-- Spent refresh tokens stay until they expire, so that a second use is noticed.
DELETE FROM oauth_tokens WHERE expires_at < NOW();

-- name: DeleteEndedOAuthConnections :exec
DELETE FROM oauth_connections c
WHERE c.revoked_at IS NOT NULL OR (
    c.created_at < NOW() - INTERVAL '1 hour'
    AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.connection_id = c.id AND t.expires_at > NOW())
);
