DROP INDEX IF EXISTS idx_incomplete_uploads_status;

ALTER TABLE incomplete_uploads
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS lease_token;
