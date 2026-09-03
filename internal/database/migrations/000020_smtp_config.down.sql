-- Drops the relay settings and the sealed password with them. Both are
-- re-enterable; nothing else references this table.
DROP TABLE IF EXISTS smtp_config;
