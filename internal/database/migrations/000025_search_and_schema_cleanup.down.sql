CREATE TABLE auth_codes (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    code_hash TEXT NOT NULL UNIQUE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_auth_codes_hash ON auth_codes(code_hash);

CREATE TYPE activity_status AS ENUM ('pending', 'started', 'success', 'failed');
CREATE TABLE activities (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    user_name VARCHAR(255),
    affected_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    project_id UUID REFERENCES projects(id) ON DELETE CASCADE,
    project_name VARCHAR(255),
    action VARCHAR(100) NOT NULL,
    status activity_status NOT NULL DEFAULT 'success',
    resource_type VARCHAR(50),
    resource_id UUID,
    resource_name VARCHAR(500),
    metadata JSONB DEFAULT '{}',
    result_message TEXT,
    acknowledged BOOLEAN DEFAULT FALSE,
    acknowledged_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);

CREATE INDEX idx_activities_user ON activities(user_id, created_at DESC);
CREATE INDEX idx_activities_affected_user ON activities(affected_user_id, created_at DESC);
CREATE INDEX idx_activities_project ON activities(project_id, created_at DESC);
CREATE INDEX idx_activities_status ON activities(status) WHERE status <> 'success';
CREATE INDEX idx_activities_unacknowledged ON activities(user_id, acknowledged) WHERE acknowledged = FALSE;
CREATE INDEX idx_activities_action ON activities(action);
CREATE INDEX idx_activities_created ON activities(created_at DESC);
CREATE INDEX idx_activities_resource ON activities(resource_type, resource_id);
CREATE INDEX idx_activities_filter ON activities(project_id, action, status, created_at DESC);

CREATE INDEX idx_users_email ON users(email);
CREATE INDEX idx_projects_slug ON projects(slug);
CREATE INDEX idx_share_links_token ON share_links(token);
CREATE INDEX idx_refresh_tokens_hash ON refresh_tokens(token_hash);
CREATE INDEX idx_pats_hash ON personal_access_tokens(token_hash);

DROP INDEX IF EXISTS idx_groups_name_trgm;
DROP INDEX IF EXISTS idx_users_name_trgm;
DROP INDEX IF EXISTS idx_users_email_trgm;
DROP INDEX IF EXISTS idx_folders_name_trgm;
DROP INDEX IF EXISTS idx_files_name_trgm;
