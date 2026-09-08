ALTER TABLE incomplete_uploads ADD COLUMN conflict_policy TEXT NOT NULL DEFAULT 'error'
    CHECK (conflict_policy IN ('error', 'skip', 'keep_both'));
ALTER TABLE upload_receipts ADD COLUMN filename TEXT NOT NULL DEFAULT '';
UPDATE upload_receipts r SET filename = f.name FROM files f WHERE f.id = r.id;

-- Folder creation/rename must serialize with the upload quota transaction.
CREATE FUNCTION check_folder_upload_name() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.deleted_at IS NULL AND NEW.parent_id IS NOT NULL THEN
        PERFORM 1 FROM projects WHERE id = NEW.project_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM files WHERE folder_id = NEW.parent_id AND name = NEW.name AND deleted_at IS NULL) THEN
            RAISE EXCEPTION 'entry name already exists' USING ERRCODE = '23505';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER folder_upload_name BEFORE INSERT OR UPDATE OF name, parent_id, deleted_at ON folders
FOR EACH ROW EXECUTE FUNCTION check_folder_upload_name();
