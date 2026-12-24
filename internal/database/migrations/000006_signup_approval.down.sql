-- Accounts waiting for approval stay deactivated, so none gains access.
DROP VIEW user_account_status;
ALTER TABLE users
    DROP CONSTRAINT users_pending_approval_deactivated,
    DROP COLUMN approval_requested_at;
DELETE FROM settings WHERE key IN ('registration_email_domains', 'registration_requires_approval');
