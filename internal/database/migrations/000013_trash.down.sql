-- Trashed rows have to go before the old constraints can come back: they are
-- free to duplicate a live name while the partial indexes are in force, and
-- ADD CONSTRAINT would fail on the first such pair. They are already deleted
-- as far as every user is concerned, so nothing visible is lost — but their
-- objects stay in the bucket with nothing pointing at them, which an operator
-- rolling this back has to clean up by hand.
DELETE FROM files   WHERE deleted_at IS NOT NULL;
DELETE FROM folders WHERE deleted_at IS NOT NULL;

DROP INDEX IF EXISTS idx_folders_trashed;
DROP INDEX IF EXISTS idx_files_trashed;

DROP INDEX IF EXISTS idx_files_name_live;
ALTER TABLE files ADD CONSTRAINT files_folder_id_name_key UNIQUE (folder_id, name);

DROP INDEX IF EXISTS idx_folders_path_live;
ALTER TABLE folders ADD CONSTRAINT folders_project_id_path_key UNIQUE (project_id, path);

ALTER TABLE folders DROP COLUMN deleted_by, DROP COLUMN deleted_at;
ALTER TABLE files   DROP COLUMN deleted_by, DROP COLUMN deleted_at;
