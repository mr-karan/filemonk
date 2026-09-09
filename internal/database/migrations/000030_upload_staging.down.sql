DELETE FROM incomplete_uploads;
DROP TABLE upload_receipts;
DROP TABLE upload_blocks;
DROP FUNCTION queue_upload_block_deletion();
DROP INDEX files_storage_key;
ALTER TABLE incomplete_uploads
    ADD COLUMN multipart_upload_id TEXT,
    ADD COLUMN part_size BIGINT,
    ADD COLUMN status TEXT NOT NULL DEFAULT 'uploading' CHECK (status IN ('uploading', 'finalizing')),
    ADD COLUMN cleanup_claimed_at TIMESTAMPTZ;
CREATE INDEX idx_incomplete_uploads_status ON incomplete_uploads (status) WHERE status = 'finalizing';
CREATE INDEX idx_incomplete_uploads_cleanup_claimed ON incomplete_uploads (cleanup_claimed_at) WHERE cleanup_claimed_at IS NOT NULL;
CREATE TABLE upload_parts (
    upload_id   UUID NOT NULL REFERENCES incomplete_uploads(id) ON DELETE CASCADE,
    part_number INTEGER NOT NULL,
    size_bytes  BIGINT NOT NULL,
    etag        TEXT NOT NULL,
    PRIMARY KEY (upload_id, part_number)
);
