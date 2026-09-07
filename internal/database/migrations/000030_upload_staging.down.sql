DELETE FROM incomplete_uploads WHERE staged;
DROP TABLE upload_receipts;
DROP TABLE upload_blocks;
DROP FUNCTION queue_upload_block_deletion();
ALTER TABLE incomplete_uploads DROP COLUMN staged;
