-- A sign-up waiting for approval is a deactivated account that also records
-- when approval was requested, so every check that refuses a deactivated
-- account refuses it too. Approving clears both columns. Declining clears only
-- the request, which leaves an ordinary deactivated account.
ALTER TABLE users
    ADD COLUMN approval_requested_at timestamptz,
    ADD CONSTRAINT users_pending_approval_deactivated
        CHECK (approval_requested_at IS NULL OR deactivated_at IS NOT NULL);

CREATE VIEW user_account_status AS
SELECT id AS user_id,
       (CASE
           WHEN approval_requested_at IS NOT NULL THEN 'pending'
           WHEN deactivated_at IS NOT NULL THEN 'deactivated'
           WHEN is_service_account OR password_hash <> '' OR oidc_provider IS NOT NULL
                OR last_sign_in_at IS NOT NULL THEN 'active'
           ELSE 'invited'
       END)::text AS status
FROM users
WHERE deleted_at IS NULL;
