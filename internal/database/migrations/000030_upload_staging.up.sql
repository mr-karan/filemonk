-- Sessions from the retired scratch-file and S3 multipart pipelines cannot be
-- resumed as staged blocks, so they end here and those uploads start again.
-- Open multipart uploads they leave behind fall to the bucket lifecycle rule.
DELETE FROM incomplete_uploads;
DROP TABLE upload_parts;
DROP INDEX idx_incomplete_uploads_status;
DROP INDEX idx_incomplete_uploads_cleanup_claimed;
ALTER TABLE incomplete_uploads
    DROP COLUMN multipart_upload_id,
    DROP COLUMN part_size,
    DROP COLUMN status,
    DROP COLUMN cleanup_claimed_at;

CREATE TABLE upload_blocks (
    storage_key TEXT PRIMARY KEY,
    upload_id UUID NOT NULL REFERENCES incomplete_uploads(id) ON DELETE CASCADE,
    block_offset BIGINT NOT NULL CHECK (block_offset >= 0),
    size_bytes BIGINT NOT NULL CHECK (size_bytes > 0),
    storage_backend TEXT NOT NULL,
    committed BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX upload_blocks_upload ON upload_blocks(upload_id, block_offset);
CREATE UNIQUE INDEX upload_blocks_committed ON upload_blocks(upload_id, block_offset) WHERE committed;

-- The block-deletion trigger looks up files by storage key on every cascaded delete.
CREATE INDEX files_storage_key ON files (storage_key);

CREATE FUNCTION queue_upload_block_deletion() RETURNS TRIGGER AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM files WHERE storage_key = OLD.storage_key) THEN
        INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
        VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + INTERVAL '2 hours');
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER delete_upload_block AFTER DELETE ON upload_blocks
FOR EACH ROW EXECUTE FUNCTION queue_upload_block_deletion();

CREATE TABLE upload_receipts (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    uploaded_by UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    size_bytes BIGINT NOT NULL,
    completed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX upload_receipts_expiry ON upload_receipts(completed_at);
