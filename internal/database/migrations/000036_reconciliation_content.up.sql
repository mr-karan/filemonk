ALTER TABLE reconciliation_cursors
    ADD COLUMN cycle_findings BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN last_cycle_findings BIGINT NOT NULL DEFAULT 0;

-- The old cursors used the age of the file row. Restart with the age of its bytes.
UPDATE reconciliation_cursors SET last_created_at = NULL, last_id = NULL
WHERE name IN ('missing_objects', 'checksum');

DROP INDEX idx_files_reconciliation_order;
CREATE INDEX idx_files_reconciliation_order
    ON files (content_created_at, id)
    WHERE deleted_at IS NULL;
