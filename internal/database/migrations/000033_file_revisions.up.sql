ALTER TABLE files ADD COLUMN revision_id UUID NOT NULL DEFAULT gen_random_uuid();
ALTER TABLE files ADD COLUMN revision_number BIGINT NOT NULL DEFAULT 1;
ALTER TABLE files ADD COLUMN content_created_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
UPDATE files SET content_created_at = updated_at;

CREATE TABLE file_revisions (
    id UUID PRIMARY KEY,
    file_id UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
    project_id UUID NOT NULL,
    revision_number BIGINT NOT NULL CHECK (revision_number > 0),
    name TEXT NOT NULL,
    storage_key TEXT NOT NULL UNIQUE,
    storage_backend TEXT NOT NULL,
    size_bytes BIGINT NOT NULL CHECK (size_bytes >= 0),
    mime_type TEXT NOT NULL,
    checksum_sha256 TEXT NOT NULL,
    uploaded_by UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE(file_id, revision_number)
);
CREATE INDEX file_revisions_reconciliation_order ON file_revisions (created_at, id);
CREATE INDEX file_revisions_project_size ON file_revisions (project_id) INCLUDE (file_id, size_bytes);

CREATE VIEW file_storage_usage AS
SELECT f.id, (f.size_bytes + COALESCE((SELECT SUM(v.size_bytes) FROM file_revisions v WHERE v.file_id = f.id), 0))::bigint AS size_bytes
FROM files f;

CREATE FUNCTION queue_revision_deletion() RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
    VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + INTERVAL '2 hours');
    INSERT INTO audit_logs (id, project_id, action, resource_type, resource_id, metadata)
    VALUES (gen_random_uuid(), (SELECT id FROM projects WHERE id = OLD.project_id), 'file.revision.purge', 'file', OLD.file_id,
        jsonb_build_object('revision_id', OLD.id, 'revision_number', OLD.revision_number, 'project_id', OLD.project_id));
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER delete_file_revision AFTER DELETE ON file_revisions
FOR EACH ROW EXECUTE FUNCTION queue_revision_deletion();

ALTER TABLE incomplete_uploads DROP CONSTRAINT incomplete_uploads_conflict_policy_check;
ALTER TABLE incomplete_uploads ADD CONSTRAINT incomplete_uploads_conflict_policy_check CHECK (conflict_policy IN ('error', 'skip', 'keep_both', 'replace'));
ALTER TABLE incomplete_uploads ADD COLUMN replace_file_id UUID;
ALTER TABLE incomplete_uploads ADD COLUMN expected_revision_id UUID;
ALTER TABLE incomplete_uploads ADD CONSTRAINT upload_replacement_target CHECK (
    (conflict_policy = 'replace' AND replace_file_id IS NOT NULL AND expected_revision_id IS NOT NULL)
    OR (conflict_policy <> 'replace' AND replace_file_id IS NULL AND expected_revision_id IS NULL)
);
ALTER TABLE upload_receipts ADD COLUMN file_id UUID;
UPDATE upload_receipts SET file_id = id;
ALTER TABLE upload_receipts ALTER COLUMN file_id SET NOT NULL;
