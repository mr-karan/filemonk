DROP TRIGGER file_entry_name ON files;
DROP FUNCTION check_file_entry_name();
DROP TRIGGER folder_entry_name ON folders;
DROP FUNCTION check_folder_entry_name();
ALTER TABLE upload_receipts DROP COLUMN filename;
ALTER TABLE incomplete_uploads DROP COLUMN conflict_policy;
