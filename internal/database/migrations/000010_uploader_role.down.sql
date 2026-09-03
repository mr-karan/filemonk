-- Postgres cannot remove a value from an enum, so this rolls back the data
-- instead of the type. Grants at a tier the previous schema's code cannot
-- interpret fall back to the read-only tier they were an upgrade from, which
-- is the access those grantees had before this migration ran.
UPDATE share_grants SET role = 'viewer' WHERE role = 'uploader';
