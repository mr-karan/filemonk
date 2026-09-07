ALTER TABLE incomplete_uploads ADD COLUMN staged BOOLEAN NOT NULL DEFAULT FALSE;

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
