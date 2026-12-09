ALTER TABLE projects ADD COLUMN default_ttl_days integer
    CHECK (default_ttl_days IS NULL OR (default_ttl_days > 0 AND personal_owner_id IS NULL));

ALTER TABLE users
    ADD COLUMN storage_quota_bytes bigint CHECK (storage_quota_bytes > 0),
    ADD COLUMN personal_quota_bytes bigint CHECK (personal_quota_bytes > 0);

CREATE INDEX file_revisions_quota_uploader ON file_revisions (uploaded_by);
CREATE INDEX files_live_quota_uploader ON files (uploaded_by) WHERE deleted_at IS NULL;

CREATE VIEW file_revision_storage AS
SELECT id AS file_id, revision_number, uploaded_by, size_bytes FROM files
UNION ALL
SELECT file_id, revision_number, uploaded_by, size_bytes FROM file_revisions;

ALTER TABLE incomplete_uploads
    ADD COLUMN quota_reserved_bytes bigint NOT NULL DEFAULT 0 CHECK (quota_reserved_bytes >= 0);
CREATE INDEX incomplete_uploads_quota_owner ON incomplete_uploads (uploaded_by) WHERE quota_reserved_bytes > 0;

ALTER TABLE pending_object_deletions
    ADD COLUMN quota_user_id uuid,
    ADD COLUMN quota_reserved_bytes bigint NOT NULL DEFAULT 0 CHECK (quota_reserved_bytes >= 0);
CREATE INDEX pending_object_deletions_quota_owner ON pending_object_deletions (quota_user_id) WHERE quota_reserved_bytes > 0;

CREATE OR REPLACE FUNCTION project_limits(target_project uuid)
RETURNS TABLE (storage_quota_bytes bigint, max_file_size_bytes bigint, default_ttl_days integer)
LANGUAGE sql STABLE
AS $$
    SELECT CASE WHEN p.personal_owner_id IS NOT NULL THEN
               COALESCE(owner.personal_quota_bytes,
                        NULLIF((SELECT value::bigint FROM settings WHERE key = 'personal_quota_bytes'), 0))
           ELSE COALESCE(p.storage_quota_bytes, team.storage_quota_bytes,
                         NULLIF((SELECT value::bigint FROM settings WHERE key = 'default_project_quota_bytes'), 0)) END,
           CASE WHEN p.personal_owner_id IS NULL THEN team.max_file_size_bytes END,
           CASE WHEN p.personal_owner_id IS NOT NULL THEN
               COALESCE((SELECT value::integer FROM settings WHERE key = 'personal_default_ttl_days'), 0)
           ELSE COALESCE(p.default_ttl_days, team.default_ttl_days) END
    FROM projects p
    LEFT JOIN users owner ON owner.id = p.personal_owner_id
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

CREATE FUNCTION user_storage_quota(target_user uuid) RETURNS bigint
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(u.storage_quota_bytes,
                    (SELECT value::bigint FROM settings WHERE key = 'user_quota_bytes'), 0)
    FROM users u WHERE u.id = target_user
$$;

CREATE FUNCTION user_storage_used(target_user uuid) RETURNS bigint
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(SUM(v.size_bytes), 0)::bigint
    FROM file_revision_storage v JOIN files f ON f.id = v.file_id
    WHERE v.uploaded_by = target_user AND f.deleted_at IS NULL
$$;

CREATE FUNCTION upload_quota_reservation_ttl() RETURNS interval
LANGUAGE sql IMMUTABLE
AS $$ SELECT interval '1 hour' $$;

CREATE FUNCTION user_storage_reserved(target_user uuid, except_object_key text, except_upload_id uuid)
RETURNS bigint
LANGUAGE sql STABLE
AS $$
    SELECT (
        COALESCE((SELECT SUM(d.quota_reserved_bytes) FROM pending_object_deletions d
                  WHERE d.quota_user_id = target_user AND d.quota_reserved_bytes > 0
                    AND d.delete_after > statement_timestamp() AND d.attempts = 0
                    AND d.storage_key IS DISTINCT FROM except_object_key), 0)
      + COALESCE((SELECT SUM(i.quota_reserved_bytes) FROM incomplete_uploads i
                  WHERE i.uploaded_by = target_user AND i.quota_reserved_bytes > 0
                    AND i.updated_at > statement_timestamp() - upload_quota_reservation_ttl()
                    AND i.id IS DISTINCT FROM except_upload_id
                    AND (i.replace_file_id IS NULL OR EXISTS (
                        SELECT 1 FROM files f WHERE f.id = i.replace_file_id AND f.deleted_at IS NULL
                          AND f.revision_id = i.expected_revision_id
                    ))), 0)
    )::bigint
$$;

-- Each transaction locks one project tree and its quota row before entry
-- rows, then takes any user quota locks in advisory key order. No user
-- quota holder acquires another project's locks. User quota locks are
-- advisory so they do not conflict with user foreign keys or account
-- lifecycle row locks. Usage is read in a separate statement after locking.
CREATE FUNCTION lock_user_storage_quotas(target_users uuid[]) RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    lock_key integer;
BEGIN
    FOR lock_key IN
        SELECT DISTINCT hashtext(id::text) FROM unnest(target_users) AS id ORDER BY 1
    LOOP
        PERFORM pg_advisory_xact_lock(4274, lock_key);
    END LOOP;
END;
$$;
