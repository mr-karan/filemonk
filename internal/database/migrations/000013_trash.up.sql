-- Trash: a delete becomes reversible.
--
-- Until now every delete destroyed the row and the object with it, so the
-- first accidental delete of a shared folder was an incident with no recovery
-- path. A stamp is enough to make it one: the row stays, the bytes stay, and
-- every listing learns to ignore it.
--
-- deleted_by is SET NULL rather than CASCADE. Who deleted something is part of
-- the story of what happened to it, and removing a departing employee must not
-- quietly purge the trash they left behind.

ALTER TABLE files
    ADD COLUMN deleted_at TIMESTAMPTZ,
    ADD COLUMN deleted_by UUID REFERENCES users(id) ON DELETE SET NULL;

ALTER TABLE folders
    ADD COLUMN deleted_at TIMESTAMPTZ,
    ADD COLUMN deleted_by UUID REFERENCES users(id) ON DELETE SET NULL;

-- The uniqueness rules have to stop counting trashed rows, in both directions.
--
-- A trashed /reports still occupying (project_id, path) means nobody can make
-- a folder called reports again until someone empties the trash — a delete
-- that blocks the next create is worse than no trash at all. And restoring is
-- impossible for the same reason from the other side: the row cannot be
-- un-stamped while a live row holds its name.
--
-- Partial indexes say exactly what the rule always meant: two *live* things
-- cannot share a name. Trashed rows are free to collide with each other and
-- with the live tree; restore is where that collision gets resolved, by
-- suffixing the name rather than refusing.
ALTER TABLE folders DROP CONSTRAINT folders_project_id_path_key;
CREATE UNIQUE INDEX idx_folders_path_live ON folders (project_id, path)
    WHERE deleted_at IS NULL;

ALTER TABLE files DROP CONSTRAINT files_folder_id_name_key;
CREATE UNIQUE INDEX idx_files_name_live ON files (folder_id, name)
    WHERE deleted_at IS NULL;

-- Trashed rows are a small minority of both tables and are read by exactly two
-- queries — the trash listing and the retention sweep — both of which want
-- only those rows. Partial indexes keep the cost of the feature off every
-- other query's back.
CREATE INDEX idx_files_trashed ON files (deleted_at) WHERE deleted_at IS NOT NULL;
CREATE INDEX idx_folders_trashed ON folders (project_id, deleted_at) WHERE deleted_at IS NOT NULL;

COMMENT ON COLUMN files.deleted_at IS
    'When the file was moved to trash. NULL means live. The stored object survives until purge.';
COMMENT ON COLUMN folders.deleted_at IS
    'When the folder was moved to trash. Every row in its subtree carries the same instant, which is what makes the delete restorable as one act.';
