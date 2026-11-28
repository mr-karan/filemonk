CREATE EXTENSION IF NOT EXISTS "uuid-ossp";
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TYPE job_status AS ENUM ('idle', 'running', 'failed');
CREATE TYPE rbac_scope AS ENUM ('instance', 'project', 'share');
CREATE TYPE resource_type AS ENUM ('file', 'folder');
CREATE TYPE share_subject_type AS ENUM ('user', 'group');
CREATE TYPE storage_backend AS ENUM ('local', 's3');
CREATE TYPE storage_credential_mode AS ENUM ('external', 'stored');
CREATE TYPE storage_location_state AS ENUM ('active', 'disabled');
CREATE TYPE user_token_purpose AS ENUM ('invite', 'password_reset');

-- Files and folders share one namespace. Both triggers lock only the parent folder
-- so they cannot invert the project-then-folder lock order used for upload quotas.
CREATE FUNCTION check_file_entry_name() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.deleted_at IS NULL THEN
        PERFORM 1 FROM folders WHERE id = NEW.folder_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM folders WHERE parent_id = NEW.folder_id AND name = NEW.name AND deleted_at IS NULL) THEN
            RAISE EXCEPTION 'entry name already exists' USING ERRCODE = '23505';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION check_folder_entry_name() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.deleted_at IS NULL AND NEW.parent_id IS NOT NULL THEN
        PERFORM 1 FROM folders WHERE id = NEW.parent_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM files WHERE folder_id = NEW.parent_id AND name = NEW.name AND deleted_at IS NULL) THEN
            RAISE EXCEPTION 'entry name already exists' USING ERRCODE = '23505';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Backups dump the database before copying objects. Keep unreferenced bytes
-- available for a dump taken before deletion.
CREATE FUNCTION object_deletion_grace() RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$
    SELECT INTERVAL '2 hours'
$$;

-- Match a path or a descendant at a slash boundary. The root contains every
-- absolute path.
CREATE FUNCTION path_within(child text, ancestor text) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$
    SELECT child = ancestor OR starts_with(child, rtrim(ancestor, '/') || '/')
$$;

CREATE FUNCTION queue_revision_deletion() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
    VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + object_deletion_grace());
    INSERT INTO audit_logs (id, project_id, action, resource_type, resource_id, metadata)
    VALUES (gen_random_uuid(), (SELECT id FROM projects WHERE id = OLD.project_id), 'file.revision.purge', 'file', OLD.file_id,
        jsonb_build_object('revision_id', OLD.id, 'revision_number', OLD.revision_number, 'project_id', OLD.project_id));
    RETURN OLD;
END;
$$;

CREATE FUNCTION queue_upload_block_deletion() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM files WHERE storage_key = OLD.storage_key) THEN
        INSERT INTO pending_object_deletions (id, storage_key, storage_backend, delete_after)
        VALUES (gen_random_uuid(), OLD.storage_key, OLD.storage_backend, NOW() + object_deletion_grace());
    END IF;
    RETURN OLD;
END;
$$;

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

CREATE FUNCTION rbac_enforce_permission_scope() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM rbac_roles rr
        JOIN rbac_permission_scopes rps
          ON rps.permission_id = NEW.permission_id
         AND rps.scope = rr.scope
        WHERE rr.id = NEW.role_id
    ) THEN
        RAISE EXCEPTION 'permission is not valid for the role scope';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION update_updated_at_column() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$;

CREATE TABLE users (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    email varchar(255) NOT NULL,
    name varchar(255) NOT NULL,
    avatar_url text,
    password_hash text DEFAULT '' NOT NULL,
    oidc_provider varchar(100),
    oidc_subject varchar(255),
    is_admin boolean DEFAULT false NOT NULL,
    is_service_account boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_sign_in_at timestamptz,
    deleted_at timestamptz,
    password_version bigint DEFAULT 0 NOT NULL,
    CONSTRAINT users_email_key UNIQUE (email),
    CONSTRAINT users_oidc_provider_oidc_subject_key UNIQUE (oidc_provider, oidc_subject),
    CONSTRAINT users_pkey PRIMARY KEY (id)
);

CREATE TABLE groups (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    name varchar(255) NOT NULL,
    description text,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    storage_quota_bytes bigint,
    max_file_size_bytes bigint,
    default_ttl_days integer,
    CONSTRAINT groups_default_ttl_days_positive CHECK (default_ttl_days IS NULL OR default_ttl_days > 0),
    CONSTRAINT groups_max_file_size_bytes_positive CHECK (max_file_size_bytes IS NULL OR max_file_size_bytes > 0),
    CONSTRAINT groups_storage_quota_bytes_positive CHECK (storage_quota_bytes IS NULL OR storage_quota_bytes > 0),
    CONSTRAINT groups_name_key UNIQUE (name),
    CONSTRAINT groups_pkey PRIMARY KEY (id),
    CONSTRAINT groups_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT
);

CREATE TABLE group_members (
    group_id uuid NOT NULL,
    user_id uuid NOT NULL,
    CONSTRAINT group_members_pkey PRIMARY KEY (group_id, user_id),
    CONSTRAINT group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES groups(id) ON DELETE CASCADE,
    CONSTRAINT group_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE rbac_permissions (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    slug varchar(100) NOT NULL,
    display_name varchar(255) NOT NULL,
    description text DEFAULT '' NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT rbac_permissions_pkey PRIMARY KEY (id),
    CONSTRAINT rbac_permissions_slug_key UNIQUE (slug)
);

CREATE TABLE rbac_roles (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    slug varchar(100) NOT NULL,
    scope rbac_scope NOT NULL,
    display_name varchar(255) NOT NULL,
    description text DEFAULT '' NOT NULL,
    rank integer DEFAULT 0 NOT NULL,
    is_builtin boolean DEFAULT false NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT rbac_roles_rank_check CHECK (rank >= 0),
    CONSTRAINT rbac_roles_pkey PRIMARY KEY (id),
    CONSTRAINT rbac_roles_scope_slug_key UNIQUE (scope, slug)
);

CREATE TABLE rbac_permission_scopes (
    permission_id uuid NOT NULL,
    scope rbac_scope NOT NULL,
    CONSTRAINT rbac_permission_scopes_pkey PRIMARY KEY (permission_id, scope),
    CONSTRAINT rbac_permission_scopes_permission_id_fkey FOREIGN KEY (permission_id) REFERENCES rbac_permissions(id) ON DELETE CASCADE
);

CREATE TABLE rbac_role_permissions (
    role_id uuid NOT NULL,
    permission_id uuid NOT NULL,
    CONSTRAINT rbac_role_permissions_pkey PRIMARY KEY (role_id, permission_id),
    CONSTRAINT rbac_role_permissions_permission_id_fkey FOREIGN KEY (permission_id) REFERENCES rbac_permissions(id) ON DELETE CASCADE,
    CONSTRAINT rbac_role_permissions_role_id_fkey FOREIGN KEY (role_id) REFERENCES rbac_roles(id) ON DELETE CASCADE
);

CREATE TABLE projects (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    name varchar(255) NOT NULL,
    slug varchar(255) NOT NULL,
    description text DEFAULT '' NOT NULL,
    owner_id uuid NOT NULL,
    storage_backend storage_backend DEFAULT 'local' NOT NULL,
    storage_quota_bytes bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    owner_group_id uuid,
    created_by_user_id uuid,
    CONSTRAINT projects_pkey PRIMARY KEY (id),
    CONSTRAINT projects_slug_key UNIQUE (slug),
    CONSTRAINT projects_created_by_user_id_fkey FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    CONSTRAINT projects_owner_group_id_fkey FOREIGN KEY (owner_group_id) REFERENCES groups(id) ON DELETE RESTRICT,
    CONSTRAINT projects_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE RESTRICT
);

CREATE TABLE project_members (
    project_id uuid NOT NULL,
    user_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    role_id uuid NOT NULL,
    CONSTRAINT project_members_pkey PRIMARY KEY (project_id, user_id),
    CONSTRAINT project_members_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT project_members_role_id_fkey FOREIGN KEY (role_id) REFERENCES rbac_roles(id),
    CONSTRAINT project_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE team_project_access (
    group_id uuid NOT NULL,
    project_id uuid NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    role_id uuid NOT NULL,
    CONSTRAINT team_project_access_pkey PRIMARY KEY (group_id, project_id),
    CONSTRAINT team_project_access_group_id_fkey FOREIGN KEY (group_id) REFERENCES groups(id) ON DELETE CASCADE,
    CONSTRAINT team_project_access_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT team_project_access_role_id_fkey FOREIGN KEY (role_id) REFERENCES rbac_roles(id)
);

COMMENT ON TABLE team_project_access IS 'Teams that can reach a project without owning it. A caller''s project role is the strongest of their project_members row and their teams'' rows here — share grants are deliberately not part of that; see internal/repository/member.go.';

CREATE TABLE folders (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    project_id uuid NOT NULL,
    parent_id uuid,
    name varchar(500) NOT NULL,
    path text NOT NULL,
    default_ttl_days integer,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamptz,
    deleted_by uuid,
    CONSTRAINT folders_pkey PRIMARY KEY (id),
    CONSTRAINT folders_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT folders_deleted_by_fkey FOREIGN KEY (deleted_by) REFERENCES users(id) ON DELETE SET NULL,
    CONSTRAINT folders_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES folders(id) ON DELETE CASCADE,
    CONSTRAINT folders_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

COMMENT ON COLUMN folders.deleted_at IS 'When the folder was moved to trash. Every row in its subtree carries the same instant, which is what makes the delete restorable as one act.';

CREATE TABLE files (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    folder_id uuid NOT NULL,
    name varchar(500) NOT NULL,
    size_bytes bigint DEFAULT 0 NOT NULL,
    mime_type varchar(255) DEFAULT 'application/octet-stream' NOT NULL,
    storage_key text NOT NULL,
    checksum_sha256 varchar(64) DEFAULT '' NOT NULL,
    metadata jsonb,
    expires_at timestamptz,
    uploaded_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamptz,
    deleted_by uuid,
    revision_id uuid DEFAULT gen_random_uuid() NOT NULL,
    revision_number bigint DEFAULT 1 NOT NULL,
    content_created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT files_pkey PRIMARY KEY (id),
    CONSTRAINT files_deleted_by_fkey FOREIGN KEY (deleted_by) REFERENCES users(id) ON DELETE SET NULL,
    CONSTRAINT files_folder_id_fkey FOREIGN KEY (folder_id) REFERENCES folders(id) ON DELETE CASCADE,
    CONSTRAINT files_uploaded_by_fkey FOREIGN KEY (uploaded_by) REFERENCES users(id) ON DELETE RESTRICT
);

COMMENT ON COLUMN files.deleted_at IS 'When the file was moved to trash. NULL means live. The stored object survives until purge.';

CREATE TABLE file_revisions (
    id uuid NOT NULL,
    file_id uuid NOT NULL,
    project_id uuid NOT NULL,
    revision_number bigint NOT NULL,
    name text NOT NULL,
    storage_key text NOT NULL,
    storage_backend text NOT NULL,
    size_bytes bigint NOT NULL,
    mime_type text NOT NULL,
    checksum_sha256 text NOT NULL,
    uploaded_by uuid NOT NULL,
    created_at timestamptz NOT NULL,
    CONSTRAINT file_revisions_revision_number_check CHECK (revision_number > 0),
    CONSTRAINT file_revisions_size_bytes_check CHECK (size_bytes >= 0),
    CONSTRAINT file_revisions_file_id_revision_number_key UNIQUE (file_id, revision_number),
    CONSTRAINT file_revisions_pkey PRIMARY KEY (id),
    CONSTRAINT file_revisions_storage_key_key UNIQUE (storage_key),
    CONSTRAINT file_revisions_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE CASCADE,
    CONSTRAINT file_revisions_uploaded_by_fkey FOREIGN KEY (uploaded_by) REFERENCES users(id) ON DELETE RESTRICT
);

CREATE TABLE share_grants (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    project_id uuid NOT NULL,
    resource_type resource_type NOT NULL,
    resource_id uuid NOT NULL,
    subject_type share_subject_type NOT NULL,
    subject_id uuid NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    role_id uuid NOT NULL,
    CONSTRAINT share_grants_pkey PRIMARY KEY (id),
    CONSTRAINT share_grants_resource_type_resource_id_subject_type_subject_key UNIQUE (resource_type, resource_id, subject_type, subject_id),
    CONSTRAINT share_grants_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT share_grants_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT share_grants_role_id_fkey FOREIGN KEY (role_id) REFERENCES rbac_roles(id)
);

CREATE TABLE share_links (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    token varchar(64) NOT NULL,
    resource_type resource_type NOT NULL,
    resource_id uuid NOT NULL,
    password_hash text,
    expires_at timestamptz,
    max_downloads integer,
    download_count integer DEFAULT 0 NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    is_active boolean DEFAULT true NOT NULL,
    allow_upload boolean DEFAULT false NOT NULL,
    project_id uuid NOT NULL,
    CONSTRAINT share_links_pkey PRIMARY KEY (id),
    CONSTRAINT share_links_token_key UNIQUE (token),
    CONSTRAINT share_links_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT share_links_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

COMMENT ON COLUMN share_links.allow_upload IS 'Folder links only: anonymous visitors may upload into the linked folder.';

CREATE TABLE settings (
    key varchar(100) NOT NULL,
    value jsonb NOT NULL,
    updated_by uuid,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT settings_pkey PRIMARY KEY (key),
    CONSTRAINT settings_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL
);

COMMENT ON TABLE settings IS 'Administrator-editable runtime settings; see internal/service/settings.go for defaults.';

CREATE TABLE smtp_config (
    id boolean DEFAULT true NOT NULL,
    host text NOT NULL,
    port integer NOT NULL,
    username text DEFAULT '' NOT NULL,
    from_address text NOT NULL,
    from_name text DEFAULT 'FileMonk' NOT NULL,
    tls_mode text DEFAULT 'starttls' NOT NULL,
    format_version integer,
    key_id text,
    nonce bytea,
    ciphertext bytea,
    updated_by uuid,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT smtp_config_id_check CHECK (id),
    CONSTRAINT smtp_config_tls_mode_check CHECK (tls_mode IN ('starttls', 'implicit', 'none')),
    CONSTRAINT smtp_config_pkey PRIMARY KEY (id),
    CONSTRAINT smtp_config_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL
);

CREATE TABLE storage_locations (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    name varchar(100) NOT NULL,
    type storage_backend NOT NULL,
    endpoint text DEFAULT '' NOT NULL,
    public_endpoint text DEFAULT '' NOT NULL,
    bucket text DEFAULT '' NOT NULL,
    root text DEFAULT '' NOT NULL,
    region text DEFAULT '' NOT NULL,
    addressing text DEFAULT 'virtual' NOT NULL,
    credential_mode storage_credential_mode DEFAULT 'external' NOT NULL,
    state storage_location_state DEFAULT 'active' NOT NULL,
    created_by uuid,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT storage_locations_addressing_check CHECK (addressing IN ('path', 'virtual')),
    CONSTRAINT storage_locations_name_key UNIQUE (name),
    CONSTRAINT storage_locations_pkey PRIMARY KEY (id),
    CONSTRAINT storage_locations_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE SET NULL
);

COMMENT ON TABLE storage_locations IS 'Storage backends as configuration rows. Identity columns are immutable once the location holds a file or an incomplete upload; see internal/service/storageconfig.go.';

CREATE TABLE storage_credentials (
    location_id uuid NOT NULL,
    format_version smallint NOT NULL,
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    ciphertext bytea NOT NULL,
    updated_by uuid,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT storage_credentials_pkey PRIMARY KEY (location_id),
    CONSTRAINT storage_credentials_location_id_fkey FOREIGN KEY (location_id) REFERENCES storage_locations(id) ON DELETE CASCADE,
    CONSTRAINT storage_credentials_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL
);

COMMENT ON TABLE storage_credentials IS 'AES-256-GCM envelopes for storage credentials. The key lives outside PostgreSQL (settings.encryption_key); plaintext never leaves the service.';

CREATE TABLE personal_access_tokens (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    user_id uuid NOT NULL,
    name varchar(255) NOT NULL,
    token_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamptz,
    last_used_at timestamptz,
    revoked_at timestamptz,
    project_id uuid,
    read_only boolean DEFAULT true NOT NULL,
    admin boolean DEFAULT false NOT NULL,
    CONSTRAINT pat_admin_scope CHECK (NOT admin OR project_id IS NULL),
    CONSTRAINT personal_access_tokens_pkey PRIMARY KEY (id),
    CONSTRAINT personal_access_tokens_token_hash_key UNIQUE (token_hash),
    CONSTRAINT personal_access_tokens_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT personal_access_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE refresh_tokens (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    user_id uuid NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamptz,
    family_id uuid NOT NULL,
    replaced_by uuid,
    CONSTRAINT refresh_tokens_pkey PRIMARY KEY (id),
    CONSTRAINT refresh_tokens_token_hash_key UNIQUE (token_hash),
    CONSTRAINT refresh_tokens_replaced_by_fkey FOREIGN KEY (replaced_by) REFERENCES refresh_tokens(id) ON DELETE SET NULL,
    CONSTRAINT refresh_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE user_invites (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    user_id uuid NOT NULL,
    token_hash text NOT NULL,
    created_by uuid,
    expires_at timestamptz NOT NULL,
    redeemed_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    purpose user_token_purpose DEFAULT 'invite' NOT NULL,
    CONSTRAINT user_invites_pkey PRIMARY KEY (id),
    CONSTRAINT user_invites_token_hash_key UNIQUE (token_hash),
    CONSTRAINT user_invites_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE SET NULL,
    CONSTRAINT user_invites_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

COMMENT ON COLUMN user_invites.token_hash IS 'SHA-256 of the invitation token. The token itself is never stored.';

CREATE TABLE incomplete_uploads (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    project_id uuid NOT NULL,
    folder_id uuid NOT NULL,
    filename varchar(500) NOT NULL,
    size_bytes bigint NOT NULL,
    offset_bytes bigint DEFAULT 0 NOT NULL,
    mime_type varchar(255) DEFAULT 'application/octet-stream' NOT NULL,
    storage_key text NOT NULL,
    checksum_state bytea,
    ttl_days integer,
    uploaded_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_token uuid,
    lease_expires_at timestamptz,
    conflict_policy text DEFAULT 'error' NOT NULL,
    replace_file_id uuid,
    expected_revision_id uuid,
    CONSTRAINT incomplete_uploads_conflict_policy_check CHECK (conflict_policy IN ('error', 'skip', 'keep_both', 'replace')),
    CONSTRAINT upload_replacement_target CHECK (
        (conflict_policy = 'replace' AND replace_file_id IS NOT NULL AND expected_revision_id IS NOT NULL)
        OR (conflict_policy <> 'replace' AND replace_file_id IS NULL AND expected_revision_id IS NULL)
    ),
    CONSTRAINT incomplete_uploads_pkey PRIMARY KEY (id),
    CONSTRAINT incomplete_uploads_folder_id_fkey FOREIGN KEY (folder_id) REFERENCES folders(id) ON DELETE CASCADE,
    CONSTRAINT incomplete_uploads_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT incomplete_uploads_uploaded_by_fkey FOREIGN KEY (uploaded_by) REFERENCES users(id) ON DELETE RESTRICT
);

CREATE TABLE upload_blocks (
    storage_key text NOT NULL,
    upload_id uuid NOT NULL,
    block_offset bigint NOT NULL,
    size_bytes bigint NOT NULL,
    storage_backend text NOT NULL,
    committed boolean DEFAULT false NOT NULL,
    CONSTRAINT upload_blocks_block_offset_check CHECK (block_offset >= 0),
    CONSTRAINT upload_blocks_size_bytes_check CHECK (size_bytes > 0),
    CONSTRAINT upload_blocks_pkey PRIMARY KEY (storage_key),
    CONSTRAINT upload_blocks_upload_id_fkey FOREIGN KEY (upload_id) REFERENCES incomplete_uploads(id) ON DELETE CASCADE
);

CREATE TABLE upload_receipts (
    id uuid NOT NULL,
    project_id uuid NOT NULL,
    uploaded_by uuid NOT NULL,
    size_bytes bigint NOT NULL,
    completed_at timestamptz DEFAULT now() NOT NULL,
    filename text DEFAULT '' NOT NULL,
    file_id uuid NOT NULL,
    CONSTRAINT upload_receipts_pkey PRIMARY KEY (id),
    CONSTRAINT upload_receipts_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    CONSTRAINT upload_receipts_uploaded_by_fkey FOREIGN KEY (uploaded_by) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE pending_object_deletions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    storage_key text NOT NULL,
    storage_backend text NOT NULL,
    delete_after timestamptz NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text,
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pending_object_deletions_pkey PRIMARY KEY (id)
);

CREATE TABLE reconciliation_cursors (
    name text NOT NULL,
    last_created_at timestamptz,
    last_id uuid,
    updated_at timestamptz DEFAULT now() NOT NULL,
    cycle_findings bigint DEFAULT 0 NOT NULL,
    last_cycle_findings bigint DEFAULT 0 NOT NULL,
    CONSTRAINT reconciliation_cursors_check CHECK ((last_created_at IS NULL) = (last_id IS NULL)),
    CONSTRAINT reconciliation_cursors_pkey PRIMARY KEY (name)
);

CREATE TABLE background_jobs (
    id text NOT NULL,
    description text DEFAULT '' NOT NULL,
    schedule varchar(100) NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    status text DEFAULT 'idle' NOT NULL,
    last_run_at timestamptz,
    last_success_at timestamptz,
    last_error text,
    next_run_at timestamptz,
    run_count integer DEFAULT 0 NOT NULL,
    fail_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_owner uuid,
    lease_expires_at timestamptz,
    CONSTRAINT background_jobs_pkey PRIMARY KEY (id)
);

CREATE TABLE job_runs (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    job_id text NOT NULL,
    status text NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamptz,
    duration_ms bigint,
    items_processed integer,
    error text,
    log text,
    CONSTRAINT job_runs_pkey PRIMARY KEY (id),
    CONSTRAINT job_runs_job_id_fkey FOREIGN KEY (job_id) REFERENCES background_jobs(id) ON DELETE CASCADE
);

CREATE TABLE audit_logs (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    project_id uuid,
    user_id uuid,
    action varchar(100) NOT NULL,
    resource_type varchar(50),
    resource_id uuid,
    ip_address text,
    user_agent text,
    metadata jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    project_label text,
    actor_label text,
    CONSTRAINT audit_logs_pkey PRIMARY KEY (id)
);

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

CREATE INDEX idx_users_active_email
    ON users (lower(email)) WHERE deleted_at IS NULL;
CREATE INDEX idx_users_email_trgm
    ON users USING gin (email gin_trgm_ops) WHERE deleted_at IS NULL;
CREATE INDEX idx_users_name_trgm
    ON users USING gin (name gin_trgm_ops) WHERE deleted_at IS NULL;

CREATE INDEX idx_groups_name_trgm
    ON groups USING gin (name gin_trgm_ops);

CREATE INDEX idx_group_members_user
    ON group_members (user_id);

CREATE INDEX idx_projects_owner
    ON projects (owner_id);
CREATE INDEX idx_projects_owner_group
    ON projects (owner_group_id);
CREATE INDEX idx_projects_storage_backend
    ON projects (storage_backend);

CREATE INDEX idx_project_members_role
    ON project_members (role_id);
CREATE INDEX idx_project_members_user
    ON project_members (user_id);

CREATE INDEX idx_team_project_access_project
    ON team_project_access (project_id);
CREATE INDEX idx_team_project_access_role
    ON team_project_access (role_id);

CREATE INDEX idx_folders_name_trgm
    ON folders USING gin (name gin_trgm_ops) WHERE deleted_at IS NULL AND name <> '';
CREATE INDEX idx_folders_parent
    ON folders (parent_id);
CREATE INDEX idx_folders_path
    ON folders (project_id, path);
CREATE UNIQUE INDEX idx_folders_path_live
    ON folders (project_id, path) WHERE deleted_at IS NULL;
CREATE INDEX idx_folders_project
    ON folders (project_id);
CREATE INDEX idx_folders_trashed
    ON folders (deleted_at, project_id) WHERE deleted_at IS NOT NULL;

CREATE INDEX files_storage_key
    ON files (storage_key);
CREATE INDEX idx_files_expires_at
    ON files (expires_at) WHERE expires_at IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX idx_files_folder
    ON files (folder_id);
CREATE INDEX idx_files_folder_size_live
    ON files (folder_id) INCLUDE (size_bytes) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX idx_files_name_live
    ON files (folder_id, name) WHERE deleted_at IS NULL;
CREATE INDEX idx_files_name_trgm
    ON files USING gin (name gin_trgm_ops) WHERE deleted_at IS NULL;
CREATE INDEX idx_files_reconciliation_order
    ON files (content_created_at, id) WHERE deleted_at IS NULL;
CREATE INDEX idx_files_trashed
    ON files (deleted_at) WHERE deleted_at IS NOT NULL;
CREATE INDEX idx_files_uploaded_by
    ON files (uploaded_by);

CREATE INDEX file_revisions_project_size
    ON file_revisions (project_id) INCLUDE (file_id, size_bytes);
CREATE INDEX file_revisions_reconciliation_order
    ON file_revisions (created_at, id);

CREATE INDEX idx_share_grants_project
    ON share_grants (project_id);
CREATE INDEX idx_share_grants_resource
    ON share_grants (resource_type, resource_id);
CREATE INDEX idx_share_grants_role
    ON share_grants (role_id);
CREATE INDEX idx_share_grants_subject
    ON share_grants (subject_type, subject_id);

CREATE INDEX idx_share_links_created_by
    ON share_links (created_by);
CREATE INDEX idx_share_links_project
    ON share_links (project_id, created_at DESC);
CREATE INDEX idx_share_links_resource
    ON share_links (resource_type, resource_id);

CREATE UNIQUE INDEX idx_storage_locations_active_type
    ON storage_locations (type) WHERE state = 'active';

CREATE INDEX idx_pats_user
    ON personal_access_tokens (user_id);
CREATE INDEX personal_access_tokens_project_id_idx
    ON personal_access_tokens (project_id) WHERE project_id IS NOT NULL;

CREATE INDEX idx_refresh_tokens_family
    ON refresh_tokens (family_id);
CREATE INDEX idx_refresh_tokens_user
    ON refresh_tokens (user_id);

CREATE INDEX idx_user_invites_live
    ON user_invites (user_id, purpose) WHERE redeemed_at IS NULL;
CREATE INDEX idx_user_invites_open
    ON user_invites (user_id) WHERE redeemed_at IS NULL;

CREATE INDEX idx_incomplete_uploads_project
    ON incomplete_uploads (project_id);
CREATE INDEX idx_incomplete_uploads_updated
    ON incomplete_uploads (updated_at);

CREATE UNIQUE INDEX upload_blocks_committed
    ON upload_blocks (upload_id, block_offset) WHERE committed;
CREATE INDEX upload_blocks_upload
    ON upload_blocks (upload_id, block_offset);

CREATE INDEX upload_receipts_expiry
    ON upload_receipts (completed_at);

CREATE INDEX idx_pending_object_deletions_due
    ON pending_object_deletions (delete_after);
CREATE UNIQUE INDEX idx_pending_object_deletions_key
    ON pending_object_deletions (storage_backend, storage_key);

CREATE INDEX idx_job_runs_job
    ON job_runs (job_id, started_at DESC);
CREATE INDEX idx_job_runs_started
    ON job_runs (started_at DESC);

CREATE INDEX idx_audit_logs_action
    ON audit_logs (action);
CREATE INDEX idx_audit_logs_created_at
    ON audit_logs (created_at DESC);
CREATE INDEX idx_audit_logs_project
    ON audit_logs (project_id, created_at DESC);
CREATE INDEX idx_audit_logs_resource
    ON audit_logs (resource_type, resource_id);
CREATE INDEX idx_audit_logs_user
    ON audit_logs (user_id, created_at DESC);

CREATE VIEW file_storage_usage AS
SELECT f.id, (f.size_bytes + COALESCE((SELECT SUM(v.size_bytes) FROM file_revisions v WHERE v.file_id = f.id), 0))::bigint AS size_bytes
FROM files f;

-- Include ownership, direct membership, and group membership in the same role lookup.
CREATE VIEW user_project_bindings AS
SELECT p.owner_id AS user_id, p.id AS project_id, rr.id AS role_id
FROM projects p JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
UNION ALL
SELECT pm.user_id, pm.project_id, pm.role_id FROM project_members pm
UNION ALL
SELECT gm.user_id, tpa.project_id, tpa.role_id
FROM team_project_access tpa JOIN group_members gm ON gm.group_id = tpa.group_id;

-- Expand group share grants into per-user bindings without widening the resource scope.
CREATE VIEW user_grant_bindings AS
SELECT sg.subject_id AS user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg WHERE sg.subject_type = 'user'
UNION ALL
SELECT gm.user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg JOIN group_members gm ON gm.group_id = sg.subject_id
WHERE sg.subject_type = 'group';

CREATE TRIGGER update_users_updated_at BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER update_groups_updated_at BEFORE UPDATE ON groups
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER rbac_role_permissions_scope BEFORE INSERT OR UPDATE ON rbac_role_permissions
    FOR EACH ROW EXECUTE FUNCTION rbac_enforce_permission_scope();

CREATE TRIGGER update_projects_updated_at BEFORE UPDATE ON projects
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER project_members_role_scope BEFORE INSERT OR UPDATE OF role_id ON project_members
    FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('project');

CREATE TRIGGER team_project_access_role_scope BEFORE INSERT OR UPDATE OF role_id ON team_project_access
    FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('project');

CREATE TRIGGER folder_entry_name BEFORE INSERT OR UPDATE OF name, parent_id, deleted_at ON folders
    FOR EACH ROW EXECUTE FUNCTION check_folder_entry_name();
CREATE TRIGGER update_folders_updated_at BEFORE UPDATE ON folders
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER file_entry_name BEFORE INSERT OR UPDATE OF name, folder_id, deleted_at ON files
    FOR EACH ROW EXECUTE FUNCTION check_file_entry_name();
CREATE TRIGGER update_files_updated_at BEFORE UPDATE ON files
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER delete_file_revision AFTER DELETE ON file_revisions
    FOR EACH ROW EXECUTE FUNCTION queue_revision_deletion();

CREATE TRIGGER share_grants_role_scope BEFORE INSERT OR UPDATE OF role_id ON share_grants
    FOR EACH ROW EXECUTE FUNCTION rbac_enforce_binding_scope('share');

CREATE TRIGGER update_incomplete_uploads_updated_at BEFORE UPDATE OF offset_bytes, checksum_state ON incomplete_uploads
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TRIGGER delete_upload_block AFTER DELETE ON upload_blocks
    FOR EACH ROW EXECUTE FUNCTION queue_upload_block_deletion();

INSERT INTO rbac_roles
    (slug, scope, display_name, description, rank, is_builtin)
VALUES
    ('viewer', 'project', 'Viewer', 'Can view and download project resources.', 1, TRUE),
    ('viewer', 'share', 'Viewer', 'Can view and download shared resources.', 1, TRUE),
    ('uploader', 'share', 'Uploader', 'Can add content without changing existing content.', 2, TRUE),
    ('editor', 'project', 'Editor', 'Can create and modify project content.', 3, TRUE),
    ('editor', 'share', 'Editor', 'Can modify resources within a share grant.', 3, TRUE),
    ('admin', 'project', 'Admin', 'Can administer a project and its membership.', 4, TRUE);

INSERT INTO rbac_permissions (slug, display_name, description)
VALUES
    ('project.create', 'Create projects', 'Create a project in this instance.'),
    ('project.read', 'View project', 'View a project metadata and contents.'),
    ('project.update', 'Edit project', 'Change a project name or description.'),
    ('project.delete', 'Delete project', 'Delete a project and retained data.'),
    ('member.read', 'View members', 'View project membership.'),
    ('member.manage', 'Manage members', 'Add, remove, or change project members.'),
    ('folder.read', 'View folders', 'View folders and their contents.'),
    ('folder.create', 'Create folders', 'Create folders below the granted scope.'),
    ('folder.rename', 'Rename folders', 'Rename folders below the granted scope.'),
    ('folder.move', 'Move folders', 'Move folders within a project.'),
    ('folder.retention.edit', 'Edit folder retention', 'Set a folder retention policy.'),
    ('folder.delete', 'Delete folders', 'Move folders to trash.'),
    ('file.read', 'View files', 'View file metadata and previews.'),
    ('file.download', 'Download files', 'Download file bytes.'),
    ('file.upload', 'Upload files', 'Upload files below the granted scope.'),
    ('file.rename', 'Rename files', 'Rename files below the granted scope.'),
    ('file.move', 'Move files', 'Move files within a project.'),
    ('file.metadata.edit', 'Edit file metadata', 'Change file expiry or metadata.'),
    ('file.delete', 'Delete files', 'Move files to trash.'),
    ('share.manage', 'Manage sharing', 'Create, change, or revoke shares.'),
    ('audit.read', 'View audit log', 'View a project audit log.'),
    ('trash.read', 'View trash', 'View recoverable deleted items.'),
    ('trash.restore', 'Restore trash', 'Restore deleted items.'),
    ('trash.purge', 'Purge trash', 'Permanently delete retained items.'),
    ('token.manage_self', 'Manage own tokens', 'Manage personal access tokens.');

INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'instance' FROM rbac_permissions
WHERE slug IN (
    'project.create', 'token.manage_self'
);
INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'project' FROM rbac_permissions
WHERE slug IN (
    'project.read', 'project.update', 'project.delete', 'member.read', 'member.manage',
    'folder.read', 'folder.create', 'folder.rename', 'folder.move', 'folder.retention.edit',
    'folder.delete', 'file.read', 'file.download', 'file.upload', 'file.rename',
    'file.move', 'file.metadata.edit', 'file.delete', 'share.manage', 'audit.read',
    'trash.read', 'trash.restore', 'trash.purge'
);
INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'share' FROM rbac_permissions
WHERE slug IN (
    'folder.read', 'folder.create', 'folder.rename', 'folder.delete',
    'file.read', 'file.download', 'file.upload', 'file.rename', 'file.delete'
);

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('project.read', 'member.read', 'folder.read', 'file.read', 'file.download', 'trash.read')
WHERE rr.slug = 'viewer' AND rr.scope = 'project';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('folder.read', 'file.read', 'file.download', 'file.upload', 'folder.create')
WHERE rr.slug = 'uploader' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('folder.read', 'file.read', 'file.download')
WHERE rr.slug = 'viewer' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'project.read', 'project.update', 'member.read', 'folder.read', 'folder.create',
    'folder.rename', 'folder.move', 'folder.retention.edit', 'folder.delete',
    'file.read', 'file.download', 'file.upload', 'file.rename', 'file.move',
    'file.metadata.edit', 'file.delete', 'share.manage', 'trash.read', 'trash.restore'
)
WHERE rr.slug = 'editor' AND rr.scope = 'project';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'folder.read', 'folder.create', 'folder.rename', 'folder.delete',
    'file.read', 'file.download', 'file.upload', 'file.rename', 'file.delete'
)
WHERE rr.slug = 'editor' AND rr.scope = 'share';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN (
    'project.read', 'project.update', 'project.delete', 'member.read', 'member.manage',
    'folder.read', 'folder.create', 'folder.rename', 'folder.move', 'folder.retention.edit',
    'folder.delete', 'file.read', 'file.download', 'file.upload', 'file.rename',
    'file.move', 'file.metadata.edit', 'file.delete', 'share.manage', 'audit.read',
    'trash.read', 'trash.restore', 'trash.purge'
)
WHERE rr.slug = 'admin' AND rr.scope = 'project';
