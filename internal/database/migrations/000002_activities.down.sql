DROP INDEX IF EXISTS idx_activities_filter;
DROP INDEX IF EXISTS idx_activities_resource;
DROP INDEX IF EXISTS idx_activities_created;
DROP INDEX IF EXISTS idx_activities_action;
DROP INDEX IF EXISTS idx_activities_unacknowledged;
DROP INDEX IF EXISTS idx_activities_status;
DROP INDEX IF EXISTS idx_activities_project;
DROP INDEX IF EXISTS idx_activities_affected_user;
DROP INDEX IF EXISTS idx_activities_user;

DROP TABLE IF EXISTS activities;

DROP TYPE IF EXISTS activity_status;
