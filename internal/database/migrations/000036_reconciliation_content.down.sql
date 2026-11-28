DROP INDEX idx_files_reconciliation_order;
CREATE INDEX idx_files_reconciliation_order
    ON files (created_at, id)
    WHERE deleted_at IS NULL;

UPDATE reconciliation_cursors SET last_created_at = NULL, last_id = NULL
WHERE name IN ('missing_objects', 'checksum');

ALTER TABLE reconciliation_cursors DROP COLUMN cycle_findings, DROP COLUMN last_cycle_findings;
