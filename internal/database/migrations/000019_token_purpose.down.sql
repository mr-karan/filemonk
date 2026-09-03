-- Password-reset tokens have no meaning without the column, so they go rather
-- than silently becoming invitations with a 45-minute life.
DELETE FROM user_invites WHERE purpose = 'password_reset';

DROP INDEX IF EXISTS idx_user_invites_live;
ALTER TABLE user_invites DROP COLUMN IF EXISTS purpose;
DROP TYPE IF EXISTS user_token_purpose;
