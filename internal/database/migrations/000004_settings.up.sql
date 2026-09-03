-- Runtime settings an administrator can change from the UI.
--
-- These are the knobs that need to change without a redeploy. Anything that
-- must be known before the database is reachable — the database URL itself,
-- the JWT secret, the listen address — stays in the HUML config file.
--
-- One row per key, value stored as JSONB so a setting can be a number, a
-- boolean or a string without a column per type.
CREATE TABLE settings (
    key         VARCHAR(100) PRIMARY KEY,
    value       JSONB        NOT NULL,
    updated_by  UUID         REFERENCES users(id) ON DELETE SET NULL,
    updated_at  TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE settings IS 'Administrator-editable runtime settings; see internal/service/settings.go for defaults.';
