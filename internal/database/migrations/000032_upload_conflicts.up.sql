ALTER TABLE incomplete_uploads ADD COLUMN conflict_policy TEXT NOT NULL DEFAULT 'error'
    CHECK (conflict_policy IN ('error', 'skip', 'keep_both'));
ALTER TABLE upload_receipts ADD COLUMN filename TEXT NOT NULL DEFAULT '';
UPDATE upload_receipts r SET filename = f.name FROM files f WHERE f.id = r.id;

-- Files and folders share one namespace inside a folder, on every write path.
-- Both triggers serialize on the parent folder row and never on the project,
-- so they cannot form a lock cycle with the upload quota transaction, which
-- locks the project first and the folder second.
CREATE FUNCTION check_folder_entry_name() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.deleted_at IS NULL AND NEW.parent_id IS NOT NULL THEN
        PERFORM 1 FROM folders WHERE id = NEW.parent_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM files WHERE folder_id = NEW.parent_id AND name = NEW.name AND deleted_at IS NULL) THEN
            RAISE EXCEPTION 'entry name already exists' USING ERRCODE = '23505';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER folder_entry_name BEFORE INSERT OR UPDATE OF name, parent_id, deleted_at ON folders
FOR EACH ROW EXECUTE FUNCTION check_folder_entry_name();

CREATE FUNCTION check_file_entry_name() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.deleted_at IS NULL THEN
        PERFORM 1 FROM folders WHERE id = NEW.folder_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM folders WHERE parent_id = NEW.folder_id AND name = NEW.name AND deleted_at IS NULL) THEN
            RAISE EXCEPTION 'entry name already exists' USING ERRCODE = '23505';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER file_entry_name BEFORE INSERT OR UPDATE OF name, folder_id, deleted_at ON files
FOR EACH ROW EXECUTE FUNCTION check_file_entry_name();
