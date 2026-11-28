CREATE FUNCTION project_storage_used(target_project uuid) RETURNS bigint
LANGUAGE sql STABLE
AS $$
    SELECT (
        (SELECT COALESCE(SUM(f.size_bytes), 0)
         FROM files f JOIN folders fo ON f.folder_id = fo.id
         WHERE fo.project_id = target_project AND f.deleted_at IS NULL)
      + (SELECT COALESCE(SUM(v.size_bytes), 0)
         FROM file_revisions v JOIN files f ON f.id = v.file_id
         WHERE v.project_id = target_project AND f.deleted_at IS NULL)
    )::bigint
$$;

CREATE FUNCTION project_limits(target_project uuid)
RETURNS TABLE (storage_quota_bytes bigint, max_file_size_bytes bigint, default_ttl_days integer)
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(p.storage_quota_bytes, team.storage_quota_bytes),
           team.max_file_size_bytes,
           team.default_ttl_days
    FROM projects p
    LEFT JOIN LATERAL (
        SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
               MIN(g.max_file_size_bytes) AS max_file_size_bytes,
               MIN(g.default_ttl_days) AS default_ttl_days
        FROM groups g
        WHERE g.id = p.owner_group_id
           OR g.id IN (SELECT tpa.group_id FROM team_project_access tpa WHERE tpa.project_id = p.id)
    ) team ON TRUE
    WHERE p.id = target_project
$$;

-- backup.sh dumps the database before mirroring objects. Keep unreferenced
-- bytes long enough for a dump taken before deletion to find its objects.
CREATE FUNCTION object_deletion_grace() RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$
    SELECT INTERVAL '2 hours'
$$;

CREATE OR REPLACE FUNCTION queue_upload_block_deletion() RETURNS TRIGGER AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM files WHERE storage_key = OLD.storage_key) THEN
        INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
        VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + object_deletion_grace());
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION queue_revision_deletion() RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
    VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + object_deletion_grace());
    INSERT INTO audit_logs (id, project_id, action, resource_type, resource_id, metadata)
    VALUES (gen_random_uuid(), (SELECT id FROM projects WHERE id = OLD.project_id), 'file.revision.purge', 'file', OLD.file_id,
        jsonb_build_object('revision_id', OLD.id, 'revision_number', OLD.revision_number, 'project_id', OLD.project_id));
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER project_members_sync_rbac_role ON project_members;
DROP TRIGGER team_project_access_sync_rbac_role ON team_project_access;
DROP TRIGGER share_grants_sync_rbac_role ON share_grants;
DROP FUNCTION rbac_sync_legacy_role();

ALTER TABLE project_members DROP COLUMN role;
ALTER TABLE team_project_access DROP COLUMN role;
ALTER TABLE share_grants DROP COLUMN role;
DROP TYPE user_role;

CREATE FUNCTION rbac_enforce_binding_scope() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    role_scope rbac_scope;
BEGIN
    SELECT scope INTO role_scope FROM rbac_roles WHERE id = NEW.role_id;
    IF role_scope IS DISTINCT FROM TG_ARGV[0]::rbac_scope THEN
        RAISE EXCEPTION 'RBAC role % cannot be assigned to %', NEW.role_id, TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_members_role_scope
BEFORE INSERT OR UPDATE OF role_id ON project_members
FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('project');

CREATE TRIGGER team_project_access_role_scope
BEFORE INSERT OR UPDATE OF role_id ON team_project_access
FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('project');

CREATE TRIGGER share_grants_role_scope
BEFORE INSERT OR UPDATE OF role_id ON share_grants
FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('share');

CREATE VIEW user_project_bindings AS
SELECT p.owner_id AS user_id, p.id AS project_id, rr.id AS role_id
FROM projects p JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
UNION ALL
SELECT pm.user_id, pm.project_id, pm.role_id FROM project_members pm
UNION ALL
SELECT gm.user_id, tpa.project_id, tpa.role_id
FROM team_project_access tpa JOIN group_members gm ON gm.group_id = tpa.group_id;

CREATE VIEW user_grant_bindings AS
SELECT sg.subject_id AS user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg WHERE sg.subject_type = 'user'
UNION ALL
SELECT gm.user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg JOIN group_members gm ON gm.group_id = sg.subject_id
WHERE sg.subject_type = 'group';

CREATE FUNCTION filtered_audit_logs(
    filter_project_id uuid,
    filter_action_prefix text,
    filter_user_id uuid,
    filter_resource_type text,
    filter_resource_id uuid,
    filter_from_at timestamptz,
    filter_to_at timestamptz,
    filter_actor_label text,
    filter_project_label text,
    filter_search text
) RETURNS SETOF audit_logs
LANGUAGE sql STABLE
AS $$
    SELECT a.* FROM audit_logs a
    WHERE (filter_project_id IS NULL OR a.project_id = filter_project_id)
      AND (filter_action_prefix IS NULL OR a.action LIKE filter_action_prefix)
      AND (filter_user_id IS NULL OR a.user_id = filter_user_id)
      AND (filter_resource_type IS NULL OR a.resource_type = filter_resource_type)
      AND (filter_resource_id IS NULL OR a.resource_id = filter_resource_id)
      AND (filter_from_at IS NULL OR a.created_at >= filter_from_at)
      AND (filter_to_at IS NULL OR a.created_at < filter_to_at)
      AND (filter_actor_label IS NULL OR a.actor_label = filter_actor_label)
      AND (filter_project_label IS NULL OR a.project_label = filter_project_label)
      AND (filter_search IS NULL OR (
          a.actor_label ILIKE filter_search
          OR a.project_label ILIKE filter_search
          OR a.resource_type ILIKE filter_search
          OR a.ip_address ILIKE filter_search
          OR a.action ILIKE filter_search
      ))
$$;
