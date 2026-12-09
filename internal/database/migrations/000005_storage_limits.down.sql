CREATE OR REPLACE FUNCTION project_limits(target_project uuid)
RETURNS TABLE (storage_quota_bytes bigint, max_file_size_bytes bigint, default_ttl_days integer)
LANGUAGE sql STABLE
AS $$
    SELECT CASE WHEN p.personal_owner_id IS NOT NULL THEN
               NULLIF((SELECT value::bigint FROM settings WHERE key = 'personal_quota_bytes'), 0)
           ELSE COALESCE(p.storage_quota_bytes, team.storage_quota_bytes) END,
           CASE WHEN p.personal_owner_id IS NULL THEN team.max_file_size_bytes END,
           CASE WHEN p.personal_owner_id IS NOT NULL THEN
               COALESCE((SELECT value::integer FROM settings WHERE key = 'personal_default_ttl_days'), 0)
           ELSE team.default_ttl_days END
    FROM projects p
    LEFT JOIN LATERAL (
        SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
               MIN(g.max_file_size_bytes) AS max_file_size_bytes,
               MIN(g.default_ttl_days) AS default_ttl_days
        FROM groups g
        WHERE g.id = p.owner_group_id
           OR g.id IN (SELECT tpa.group_id FROM team_project_access tpa WHERE tpa.project_id = p.id)
    ) team ON p.personal_owner_id IS NULL
    WHERE p.id = target_project
$$;

DROP FUNCTION lock_user_storage_quotas(uuid[]), user_storage_used(uuid), user_storage_quota(uuid);

DROP FUNCTION user_storage_reserved(uuid, text, uuid), upload_quota_reservation_ttl();
DROP VIEW file_revision_storage;
DROP INDEX pending_object_deletions_quota_owner, incomplete_uploads_quota_owner, files_live_quota_uploader, file_revisions_quota_uploader;
ALTER TABLE pending_object_deletions DROP COLUMN quota_user_id, DROP COLUMN quota_reserved_bytes;
ALTER TABLE incomplete_uploads DROP COLUMN quota_reserved_bytes;
ALTER TABLE users DROP COLUMN storage_quota_bytes, DROP COLUMN personal_quota_bytes;
ALTER TABLE projects DROP COLUMN default_ttl_days;
DELETE FROM settings WHERE key IN ('default_project_quota_bytes', 'user_quota_bytes', 'personal_max_ttl_days');
