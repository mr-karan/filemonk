-- 'uploader' sits between viewer and editor: it may add to a shared folder but
-- may not delete or rename what is already there. Ordering the value into the
-- enum rather than appending it keeps the type's own ordering meaningful.
--
-- This file holds exactly one statement on purpose. The migration runner sends
-- a file to Postgres as a single simple query, and a simple query carrying more
-- than one statement runs inside an implicit transaction block — which
-- ALTER TYPE ... ADD VALUE refuses to do on older servers. Adding a second
-- statement here would break the migration on those, not on ours.
ALTER TYPE user_role ADD VALUE IF NOT EXISTS 'uploader' AFTER 'viewer';
