DROP INDEX IF EXISTS idx_incomplete_uploads_cleanup_claimed;

ALTER TABLE incomplete_uploads
    DROP COLUMN IF EXISTS cleanup_claimed_at;
