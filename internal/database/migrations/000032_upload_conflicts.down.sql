DROP TRIGGER folder_upload_name ON folders;
DROP FUNCTION check_folder_upload_name();
ALTER TABLE upload_receipts DROP COLUMN filename;
ALTER TABLE incomplete_uploads DROP COLUMN conflict_policy;
