DROP FUNCTION filtered_audit_logs;

DROP VIEW user_grant_bindings;
DROP VIEW user_project_bindings;
DROP TRIGGER project_members_role_scope ON project_members;
DROP TRIGGER team_project_access_role_scope ON team_project_access;
DROP TRIGGER share_grants_role_scope ON share_grants;
DROP FUNCTION rbac_enforce_binding_scope();

CREATE TYPE user_role AS ENUM ('viewer', 'uploader', 'editor', 'admin');

ALTER TABLE project_members ADD COLUMN role user_role NOT NULL DEFAULT 'viewer';
UPDATE project_members binding
SET role = CASE WHEN rr.slug IN ('admin', 'editor', 'uploader', 'viewer') THEN rr.slug::user_role ELSE 'viewer'::user_role END
FROM rbac_roles rr WHERE rr.id = binding.role_id;

ALTER TABLE team_project_access ADD COLUMN role user_role NOT NULL DEFAULT 'editor';
UPDATE team_project_access binding
SET role = CASE WHEN rr.slug IN ('admin', 'editor', 'uploader', 'viewer') THEN rr.slug::user_role ELSE 'viewer'::user_role END
FROM rbac_roles rr WHERE rr.id = binding.role_id;

ALTER TABLE share_grants ADD COLUMN role user_role NOT NULL DEFAULT 'viewer';
UPDATE share_grants binding
SET role = CASE WHEN rr.slug IN ('admin', 'editor', 'uploader', 'viewer') THEN rr.slug::user_role ELSE 'viewer'::user_role END
FROM rbac_roles rr WHERE rr.id = binding.role_id;

CREATE OR REPLACE FUNCTION rbac_sync_legacy_role()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    normalized_slug TEXT;
    normalized_role UUID;
    normalized_scope rbac_scope;
BEGIN
    IF TG_OP = 'UPDATE'
       AND NEW.role IS DISTINCT FROM OLD.role
       AND NEW.role_id IS NOT DISTINCT FROM OLD.role_id THEN
        SELECT id INTO normalized_role
        FROM rbac_roles
        WHERE slug = NEW.role::text
          AND scope = CASE TG_TABLE_NAME
              WHEN 'share_grants' THEN 'share'::rbac_scope
              ELSE 'project'::rbac_scope
          END;
        IF normalized_role IS NULL THEN
            RAISE EXCEPTION 'unknown RBAC role %', NEW.role;
        END IF;
        NEW.role_id := normalized_role;
    ELSIF NEW.role_id IS NULL THEN
        SELECT id INTO normalized_role
        FROM rbac_roles
        WHERE slug = NEW.role::text
          AND scope = CASE TG_TABLE_NAME
              WHEN 'share_grants' THEN 'share'::rbac_scope
              ELSE 'project'::rbac_scope
          END;
        IF normalized_role IS NULL THEN
            RAISE EXCEPTION 'unknown RBAC role %', NEW.role;
        END IF;
        NEW.role_id := normalized_role;
    END IF;

    SELECT slug, scope INTO normalized_slug, normalized_scope
    FROM rbac_roles
    WHERE id = NEW.role_id;
    IF normalized_slug IS NULL THEN
        RAISE EXCEPTION 'unknown RBAC role id %', NEW.role_id;
    END IF;

    IF normalized_slug IN ('viewer', 'uploader', 'editor', 'admin') THEN
        NEW.role := normalized_slug::user_role;
    ELSE
        NEW.role := 'viewer';
    END IF;

    IF (TG_TABLE_NAME IN ('project_members', 'team_project_access') AND normalized_scope <> 'project')
       OR (TG_TABLE_NAME = 'share_grants' AND normalized_scope <> 'share') THEN
        RAISE EXCEPTION 'RBAC role % cannot be assigned to %', normalized_slug, TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_members_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON project_members
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();
CREATE TRIGGER team_project_access_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON team_project_access
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();
CREATE TRIGGER share_grants_sync_rbac_role
BEFORE INSERT OR UPDATE OF role, role_id ON share_grants
FOR EACH ROW EXECUTE FUNCTION rbac_sync_legacy_role();

CREATE OR REPLACE FUNCTION queue_upload_block_deletion() RETURNS TRIGGER AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM files WHERE storage_key = OLD.storage_key) THEN
        INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
        VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + INTERVAL '2 hours');
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION queue_revision_deletion() RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
    VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + INTERVAL '2 hours');
    INSERT INTO audit_logs (id, project_id, action, resource_type, resource_id, metadata)
    VALUES (gen_random_uuid(), (SELECT id FROM projects WHERE id = OLD.project_id), 'file.revision.purge', 'file', OLD.file_id,
        jsonb_build_object('revision_id', OLD.id, 'revision_number', OLD.revision_number, 'project_id', OLD.project_id));
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

DROP FUNCTION object_deletion_grace();
DROP FUNCTION project_limits(uuid);
DROP FUNCTION project_storage_used(uuid);
