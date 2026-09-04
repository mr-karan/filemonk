-- Retain an expired-upload cleanup claim separately from updated_at. Leasing a
-- cleanup changes updated_at through the generic trigger, but must not make a
-- failed cleanup look like fresh client activity forever.
ALTER TABLE incomplete_uploads
    ADD COLUMN cleanup_claimed_at TIMESTAMPTZ;

CREATE INDEX idx_incomplete_uploads_cleanup_claimed
    ON incomplete_uploads (cleanup_claimed_at)
    WHERE cleanup_claimed_at IS NOT NULL;
