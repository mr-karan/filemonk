-- Accelerate the leading-wildcard searches used by the file browser and admin
-- pickers. B-tree indexes cannot service ILIKE '%term%' predicates.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX idx_files_name_trgm
    ON files USING GIN (name gin_trgm_ops)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_folders_name_trgm
    ON folders USING GIN (name gin_trgm_ops)
    WHERE deleted_at IS NULL AND name <> '';
CREATE INDEX idx_users_email_trgm
    ON users USING GIN (email gin_trgm_ops)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_users_name_trgm
    ON users USING GIN (name gin_trgm_ops)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_groups_name_trgm
    ON groups USING GIN (name gin_trgm_ops);

-- UNIQUE constraints already own equivalent B-tree indexes for these columns.
DROP INDEX IF EXISTS idx_users_email;
DROP INDEX IF EXISTS idx_projects_slug;
DROP INDEX IF EXISTS idx_share_links_token;
DROP INDEX IF EXISTS idx_refresh_tokens_hash;
DROP INDEX IF EXISTS idx_pats_hash;

-- These tables have no runtime readers or writers. Authentication uses OIDC
-- state cookies and direct code exchange; user-facing activity uses audit_logs.
DROP TABLE IF EXISTS activities;
DROP TYPE IF EXISTS activity_status;
DROP TABLE IF EXISTS auth_codes;
