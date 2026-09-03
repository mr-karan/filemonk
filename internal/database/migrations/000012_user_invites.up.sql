-- Invitations: how a person an administrator creates gets a way in.
--
-- Creating an account produced a row with an empty password hash, which the
-- password login refuses, and no OIDC identity worth anything. The account
-- existed and nobody could sign in to it. An invitation is the missing half:
-- the administrator hands the token over out of band and the recipient sets
-- their own password with it, so no administrator ever knows a user's password.
--
-- Only the hash is stored, exactly as personal access tokens do it. A stolen
-- database gives up no usable invitation, and the raw token exists only in the
-- response that created it.
CREATE TABLE user_invites (
    id          UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash  TEXT NOT NULL UNIQUE,
    -- Kept for the audit trail; nulled rather than cascaded so removing an
    -- administrator does not erase the record of who invited whom.
    created_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    redeemed_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Redemption looks the row up by hash; every other read is "what is still
-- outstanding for this user", which is what issuing a replacement has to
-- retire.
CREATE INDEX idx_user_invites_open ON user_invites (user_id) WHERE redeemed_at IS NULL;

COMMENT ON COLUMN user_invites.token_hash IS
    'SHA-256 of the invitation token. The token itself is never stored.';
