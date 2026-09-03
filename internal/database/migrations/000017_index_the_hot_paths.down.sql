-- Restore the indexes as 000013 and 000001 defined them.
DROP INDEX IF EXISTS idx_files_folder_size_live;
DROP INDEX IF EXISTS idx_projects_storage_backend;

DROP INDEX IF EXISTS idx_folders_trashed;
CREATE INDEX idx_folders_trashed
	ON folders (project_id, deleted_at)
	WHERE deleted_at IS NOT NULL;

DROP INDEX IF EXISTS idx_files_expires_at;
CREATE INDEX idx_files_expires_at
	ON files (expires_at)
	WHERE expires_at IS NOT NULL;
