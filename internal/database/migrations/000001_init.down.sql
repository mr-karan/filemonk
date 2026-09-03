DROP TRIGGER IF EXISTS update_incomplete_uploads_updated_at ON incomplete_uploads;
DROP TRIGGER IF EXISTS update_groups_updated_at ON groups;
DROP TRIGGER IF EXISTS update_files_updated_at ON files;
DROP TRIGGER IF EXISTS update_folders_updated_at ON folders;
DROP TRIGGER IF EXISTS update_projects_updated_at ON projects;
DROP TRIGGER IF EXISTS update_users_updated_at ON users;

DROP FUNCTION IF EXISTS update_updated_at_column();

DROP TABLE IF EXISTS upload_parts;
DROP TABLE IF EXISTS incomplete_uploads;
DROP TABLE IF EXISTS personal_access_tokens;
DROP TABLE IF EXISTS auth_codes;
DROP TABLE IF EXISTS refresh_tokens;
DROP TABLE IF EXISTS audit_logs_default;
DROP TABLE IF EXISTS audit_logs;
DROP TABLE IF EXISTS share_grants;
DROP TABLE IF EXISTS share_links;
DROP TABLE IF EXISTS group_members;
DROP TABLE IF EXISTS groups;
DROP TABLE IF EXISTS files;
DROP TABLE IF EXISTS folders;
DROP TABLE IF EXISTS project_members;
DROP TABLE IF EXISTS projects;
DROP TABLE IF EXISTS users;

DROP TYPE IF EXISTS share_subject_type;
DROP TYPE IF EXISTS resource_type;
DROP TYPE IF EXISTS storage_backend;
DROP TYPE IF EXISTS user_role;

DROP EXTENSION IF EXISTS "uuid-ossp";
