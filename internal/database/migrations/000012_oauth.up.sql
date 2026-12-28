CREATE TABLE oauth_connections (
    id uuid PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    -- The https address of the document that describes the app.
    client_id text NOT NULL,
    client_name text NOT NULL,
    project_id uuid REFERENCES projects(id) ON DELETE CASCADE,
    read_only boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    revoked_at timestamptz
);
CREATE INDEX idx_oauth_connections_user ON oauth_connections (user_id);
CREATE INDEX idx_oauth_connections_project ON oauth_connections (project_id) WHERE project_id IS NOT NULL;

CREATE TABLE oauth_tokens (
    id uuid PRIMARY KEY,
    connection_id uuid NOT NULL REFERENCES oauth_connections(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('code', 'access', 'refresh')),
    token_hash text NOT NULL UNIQUE,
    -- Only a code has these two.
    redirect_uri text,
    code_challenge text,
    expires_at timestamptz NOT NULL,
    -- A code or refresh token works once. A second use ends the connection.
    used_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_oauth_tokens_connection ON oauth_tokens (connection_id);
