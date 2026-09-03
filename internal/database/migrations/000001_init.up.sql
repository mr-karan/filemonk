-- Initial schema for FileMonk
-- Creates all core tables: users, projects, folders, files, auth tokens,
-- groups, share links/grants, audit logs, and incomplete uploads.

CREATE EXTENSION IF NOT EXISTS "uuid-ossp";

-- ─── Enum types ───────────────────────────────────────────────────────────────

CREATE TYPE user_role AS ENUM ('viewer', 'editor', 'admin');

CREATE TYPE storage_backend AS ENUM ('local', 's3');

CREATE TYPE resource_type AS ENUM ('file', 'folder');

CREATE TYPE share_subject_type AS ENUM ('user', 'group');

-- ─── Users ────────────────────────────────────────────────────────────────────

CREATE TABLE users (
    id                UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    email             VARCHAR(255) NOT NULL UNIQUE,
    name              VARCHAR(255) NOT NULL,
    avatar_url        TEXT,
    password_hash     TEXT NOT NULL DEFAULT '',
    oidc_provider     VARCHAR(100),
    oidc_subject      VARCHAR(255),
    is_admin          BOOLEAN NOT NULL DEFAULT FALSE,
    is_service_account BOOLEAN NOT NULL DEFAULT FALSE,
    created_at        TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),

    UNIQUE (oidc_provider, oidc_subject)
);

CREATE INDEX idx_users_email ON users(email);

-- ─── Projects ─────────────────────────────────────────────────────────────────

CREATE TABLE projects (
    id                   UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    name                 VARCHAR(255) NOT NULL,
    slug                 VARCHAR(255) NOT NULL UNIQUE,
    description          TEXT NOT NULL DEFAULT '',
    owner_id             UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    storage_backend      storage_backend NOT NULL DEFAULT 'local',
    storage_quota_bytes  BIGINT,
    created_at           TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_projects_owner ON projects(owner_id);
CREATE INDEX idx_projects_slug  ON projects(slug);

-- Project membership

CREATE TABLE project_members (
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id)    ON DELETE CASCADE,
    role       user_role NOT NULL DEFAULT 'viewer',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    PRIMARY KEY (project_id, user_id)
);

CREATE INDEX idx_project_members_user ON project_members(user_id);

-- ─── Folders ──────────────────────────────────────────────────────────────────

CREATE TABLE folders (
    id               UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    project_id       UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    parent_id        UUID REFERENCES folders(id) ON DELETE CASCADE,
    name             VARCHAR(500) NOT NULL,
    path             TEXT NOT NULL,           -- materialised path e.g. "/docs/reports"
    default_ttl_days INTEGER,
    created_by       UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at       TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),

    UNIQUE (project_id, path)
);

CREATE INDEX idx_folders_project    ON folders(project_id);
CREATE INDEX idx_folders_parent     ON folders(parent_id);
CREATE INDEX idx_folders_path       ON folders(project_id, path);

-- ─── Files ────────────────────────────────────────────────────────────────────

CREATE TABLE files (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    folder_id       UUID NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    name            VARCHAR(500) NOT NULL,
    size_bytes      BIGINT NOT NULL DEFAULT 0,
    mime_type       VARCHAR(255) NOT NULL DEFAULT 'application/octet-stream',
    storage_key     TEXT NOT NULL,
    checksum_sha256 VARCHAR(64) NOT NULL DEFAULT '',
    metadata        JSONB,
    expires_at      TIMESTAMP WITH TIME ZONE,
    uploaded_by     UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),

    UNIQUE (folder_id, name)
);

CREATE INDEX idx_files_folder     ON files(folder_id);
CREATE INDEX idx_files_expires_at ON files(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_files_uploaded_by ON files(uploaded_by);

-- ─── Groups ───────────────────────────────────────────────────────────────────

CREATE TABLE groups (
    id          UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    name        VARCHAR(255) NOT NULL UNIQUE,
    description TEXT,
    created_by  UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at  TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE TABLE group_members (
    group_id UUID NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id  UUID NOT NULL REFERENCES users(id)  ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);

CREATE INDEX idx_group_members_user ON group_members(user_id);

-- ─── Share links (public token-gated URLs) ────────────────────────────────────

CREATE TABLE share_links (
    id             UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    token          VARCHAR(64) NOT NULL UNIQUE,
    resource_type  resource_type NOT NULL,
    resource_id    UUID NOT NULL,
    password_hash  TEXT,
    expires_at     TIMESTAMP WITH TIME ZONE,
    max_downloads  INTEGER,
    download_count INTEGER NOT NULL DEFAULT 0,
    created_by     UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at     TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    is_active      BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE INDEX idx_share_links_token       ON share_links(token);
CREATE INDEX idx_share_links_resource    ON share_links(resource_type, resource_id);
CREATE INDEX idx_share_links_created_by  ON share_links(created_by);

-- ─── Share grants (direct user/group permissions on a resource) ───────────────

CREATE TABLE share_grants (
    id            UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    project_id    UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    resource_type resource_type NOT NULL,
    resource_id   UUID NOT NULL,
    subject_type  share_subject_type NOT NULL,
    subject_id    UUID NOT NULL,
    role          user_role NOT NULL DEFAULT 'viewer',
    created_by    UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at    TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),

    UNIQUE (resource_type, resource_id, subject_type, subject_id)
);

CREATE INDEX idx_share_grants_resource ON share_grants(resource_type, resource_id);
CREATE INDEX idx_share_grants_subject  ON share_grants(subject_type, subject_id);
CREATE INDEX idx_share_grants_project  ON share_grants(project_id);

-- ─── Authentication tokens ────────────────────────────────────────────────────

CREATE TABLE refresh_tokens (
    id         UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TIMESTAMP WITH TIME ZONE NOT NULL,
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMP WITH TIME ZONE
);

CREATE INDEX idx_refresh_tokens_user      ON refresh_tokens(user_id);
CREATE INDEX idx_refresh_tokens_hash      ON refresh_tokens(token_hash);

CREATE TABLE auth_codes (
    id         UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    code_hash  TEXT NOT NULL UNIQUE,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TIMESTAMP WITH TIME ZONE NOT NULL,
    used_at    TIMESTAMP WITH TIME ZONE,
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_auth_codes_hash ON auth_codes(code_hash);

CREATE TABLE personal_access_tokens (
    id          UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name        VARCHAR(255) NOT NULL,
    token_hash  TEXT NOT NULL UNIQUE,
    created_at  TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    expires_at  TIMESTAMP WITH TIME ZONE,
    last_used_at TIMESTAMP WITH TIME ZONE,
    revoked_at  TIMESTAMP WITH TIME ZONE
);

CREATE INDEX idx_pats_user ON personal_access_tokens(user_id);
CREATE INDEX idx_pats_hash ON personal_access_tokens(token_hash);

-- ─── Audit logs ───────────────────────────────────────────────────────────────

CREATE TABLE audit_logs (
    id            UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    project_id    UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id       UUID REFERENCES users(id) ON DELETE SET NULL,
    action        VARCHAR(100) NOT NULL,
    resource_type VARCHAR(50)  NOT NULL,
    resource_id   UUID         NOT NULL,
    ip_address    TEXT,
    user_agent    TEXT,
    metadata      JSONB,
    created_at    TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_audit_logs_project    ON audit_logs(project_id, created_at DESC);
CREATE INDEX idx_audit_logs_user       ON audit_logs(user_id, created_at DESC);
CREATE INDEX idx_audit_logs_resource   ON audit_logs(resource_type, resource_id);
CREATE INDEX idx_audit_logs_action     ON audit_logs(action);

-- ─── Incomplete (TUS) uploads ─────────────────────────────────────────────────

CREATE TABLE incomplete_uploads (
    id                  UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    project_id          UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    folder_id           UUID NOT NULL REFERENCES folders(id)  ON DELETE CASCADE,
    filename            VARCHAR(500) NOT NULL,
    size_bytes          BIGINT NOT NULL,
    offset_bytes        BIGINT NOT NULL DEFAULT 0,
    mime_type           VARCHAR(255) NOT NULL DEFAULT 'application/octet-stream',
    storage_key         TEXT NOT NULL,
    multipart_upload_id TEXT,
    part_size           BIGINT,
    checksum_state      BYTEA,
    ttl_days            INTEGER,
    uploaded_by         UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at          TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_incomplete_uploads_project ON incomplete_uploads(project_id);
CREATE INDEX idx_incomplete_uploads_updated ON incomplete_uploads(updated_at);

CREATE TABLE upload_parts (
    upload_id   UUID NOT NULL REFERENCES incomplete_uploads(id) ON DELETE CASCADE,
    part_number INTEGER NOT NULL,
    size_bytes  BIGINT NOT NULL,
    etag        TEXT NOT NULL,
    PRIMARY KEY (upload_id, part_number)
);

-- ─── Triggers: keep updated_at current ────────────────────────────────────────

CREATE OR REPLACE FUNCTION update_updated_at_column()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER update_users_updated_at
    BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_projects_updated_at
    BEFORE UPDATE ON projects
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_folders_updated_at
    BEFORE UPDATE ON folders
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_files_updated_at
    BEFORE UPDATE ON files
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_groups_updated_at
    BEFORE UPDATE ON groups
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_incomplete_uploads_updated_at
    BEFORE UPDATE ON incomplete_uploads
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();
