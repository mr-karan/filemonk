-- Give credential tokens a purpose, so an invitation and a password reset can
-- share one table without interfering with each other.
--
-- One table rather than two because redemption is the same act either way:
-- spend the token, set the password, revoke every live session. Two tables
-- would mean two near-identical conditional-UPDATE functions, and this
-- codebase's recurring defect is a rule that holds on three paths out of four.
-- The differences are parameters — lifetime, who may issue one, what the audit
-- log calls it — not structure.
--
-- Existing rows are invitations, which is what the table held until now.
CREATE TYPE user_token_purpose AS ENUM ('invite', 'password_reset');

ALTER TABLE user_invites
	ADD COLUMN purpose user_token_purpose NOT NULL DEFAULT 'invite';

-- Retiring outstanding tokens is scoped by purpose, and this index is what
-- makes that lookup a scan of one person's tokens rather than the table.
--
-- The scoping matters for more than speed: if a reset request retired a
-- pending invitation, anyone who knows a colleague's address could break their
-- onboarding link on demand, without ever authenticating.
CREATE INDEX idx_user_invites_live
	ON user_invites (user_id, purpose)
	WHERE redeemed_at IS NULL;
