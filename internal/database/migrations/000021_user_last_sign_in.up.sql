-- Record when a person last established a new authenticated session.
--
-- A refresh-token row is created for password login, OIDC login and successful
-- invitation/reset redemption. Refreshing an existing session does not create
-- one, so this is an explicit sign-in timestamp rather than a last-seen field.
ALTER TABLE users
    ADD COLUMN last_sign_in_at TIMESTAMPTZ;

-- Preserve useful history for existing accounts. The refresh token itself is
-- hashed and irrelevant here; its creation time is the durable evidence that
-- authentication completed.
UPDATE users AS u
SET last_sign_in_at = sign_ins.last_sign_in_at
FROM (
    SELECT user_id, MAX(created_at) AS last_sign_in_at
    FROM refresh_tokens
    GROUP BY user_id
) AS sign_ins
WHERE sign_ins.user_id = u.id;
