-- Deleting an account keeps its projects, files, folders, and teams. Attribution
-- references use ON DELETE RESTRICT, so physical deletion worked only for a
-- brand-new account and returned 500 after the account owned data. Nullable
-- attribution such as projects.created_by_user_id now points to the same
-- deleted account row.
--
-- deleted_at blocks authentication and listings but keeps the account ID for
-- historical rows. The same transaction revokes access, credentials, and live
-- grants, then anonymises the identity so administrators can invite the
-- original address again.
ALTER TABLE users ADD COLUMN deleted_at TIMESTAMPTZ;

CREATE INDEX idx_users_active_email
    ON users (LOWER(email))
    WHERE deleted_at IS NULL;
