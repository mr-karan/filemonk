DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM file_revisions) OR EXISTS (SELECT 1 FROM incomplete_uploads WHERE conflict_policy = 'replace') THEN
        RAISE EXCEPTION 'Cannot remove version history while retained revisions or replacement uploads exist';
    END IF;
END $$;
ALTER TABLE upload_receipts DROP COLUMN file_id;
ALTER TABLE incomplete_uploads DROP CONSTRAINT upload_replacement_target;
ALTER TABLE incomplete_uploads DROP COLUMN replace_file_id, DROP COLUMN expected_revision_id;
ALTER TABLE incomplete_uploads DROP CONSTRAINT incomplete_uploads_conflict_policy_check;
ALTER TABLE incomplete_uploads ADD CONSTRAINT incomplete_uploads_conflict_policy_check CHECK (conflict_policy IN ('error', 'skip', 'keep_both'));
DROP VIEW file_storage_usage;
DROP TABLE file_revisions;
DROP FUNCTION queue_revision_deletion();
ALTER TABLE files DROP COLUMN revision_id, DROP COLUMN revision_number, DROP COLUMN content_created_at;
