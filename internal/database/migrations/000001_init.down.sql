DROP VIEW user_grant_bindings, user_project_bindings, file_storage_usage;

DROP FUNCTION filtered_audit_logs(uuid, text, uuid, text, uuid, timestamptz, timestamptz, text, text, text);

DROP TABLE audit_logs;
DROP TABLE job_runs;
DROP TABLE background_jobs;
DROP TABLE reconciliation_cursors;
DROP TABLE pending_object_deletions;
DROP TABLE upload_receipts;
DROP TABLE upload_blocks;
DROP TABLE incomplete_uploads;
DROP TABLE user_invites;
DROP TABLE refresh_tokens;
DROP TABLE personal_access_tokens;
DROP TABLE storage_credentials;
DROP TABLE storage_locations;
DROP TABLE smtp_config;
DROP TABLE settings;
DROP TABLE share_links;
DROP TABLE share_grants;
DROP TABLE file_revisions;
DROP TABLE files;
DROP TABLE folders;
DROP TABLE team_project_access;
DROP TABLE project_members;
DROP TABLE projects;
DROP TABLE rbac_role_permissions;
DROP TABLE rbac_permission_scopes;
DROP TABLE rbac_roles;
DROP TABLE rbac_permissions;
DROP TABLE group_members;
DROP TABLE groups;
DROP TABLE users;

DROP FUNCTION check_file_entry_name();
DROP FUNCTION check_folder_entry_name();
DROP FUNCTION object_deletion_grace();
DROP FUNCTION path_within(text, text);
DROP FUNCTION project_limits(uuid);
DROP FUNCTION project_storage_used(uuid);
DROP FUNCTION queue_revision_deletion();
DROP FUNCTION queue_upload_block_deletion();
DROP FUNCTION rbac_enforce_binding_scope();
DROP FUNCTION rbac_enforce_permission_scope();
DROP FUNCTION update_updated_at_column();

DROP TYPE job_status;
DROP TYPE rbac_scope;
DROP TYPE resource_type;
DROP TYPE share_subject_type;
DROP TYPE storage_backend;
DROP TYPE storage_credential_mode;
DROP TYPE storage_location_state;
DROP TYPE user_token_purpose;

-- The extensions stay. The up migration installs them only if missing, so they
-- may predate FileMonk or be shared with other schemas in this database.
