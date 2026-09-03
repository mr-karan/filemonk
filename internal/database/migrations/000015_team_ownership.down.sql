-- Rolling back gives up every team's ownership, access and limits: the columns
-- are the only record of them. Project membership is untouched, so nobody loses
-- a project they were a direct member of, but anyone who reached a project only
-- through their team loses it.
DROP TABLE IF EXISTS team_project_access;

ALTER TABLE groups
    DROP CONSTRAINT IF EXISTS groups_storage_quota_bytes_positive,
    DROP CONSTRAINT IF EXISTS groups_max_file_size_bytes_positive,
    DROP CONSTRAINT IF EXISTS groups_default_ttl_days_positive;

ALTER TABLE groups
    DROP COLUMN IF EXISTS storage_quota_bytes,
    DROP COLUMN IF EXISTS max_file_size_bytes,
    DROP COLUMN IF EXISTS default_ttl_days;

DROP INDEX IF EXISTS idx_projects_owner_group;

ALTER TABLE projects
    DROP COLUMN IF EXISTS owner_group_id,
    DROP COLUMN IF EXISTS created_by_user_id;

-- The 'Everyone' group is left in place. It holds real membership by now, and
-- guessing that a group with that name was ours is how a migration deletes
-- something an administrator built.
