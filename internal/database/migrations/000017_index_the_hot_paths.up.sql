-- Indexes for the three queries that grow with the data rather than with the
-- request.
--
-- CONCURRENTLY is deliberately not used: golang-migrate wraps each migration in
-- a transaction and CREATE INDEX CONCURRENTLY cannot run inside one. These take
-- an exclusive lock for the duration of the build, which on a first deployment
-- is a table with no rows in it. An instance that has been running for a while
-- should build them by hand with CONCURRENTLY and then mark this version
-- applied, rather than take a write lock on files during business hours.

-- ── The quota check ─────────────────────────────────────────────────────────
-- CreateFileWithinQuota sums size_bytes over every live file in the project
-- while holding the project's row lock, so this scan is inside the critical
-- section of every upload and concurrent uploads to one project serialise on
-- it.
--
-- idx_files_name_live already leads on folder_id, but it carries `name`, not
-- `size_bytes` — so the planner walks the index and then fetches every heap
-- tuple to read the one column it actually wants. INCLUDE puts size_bytes in
-- the leaf pages and makes it an index-only scan: no heap access, roughly an
-- order of magnitude less I/O, and the lock is held for correspondingly less
-- time.
--
-- Not a stored counter on projects, which is the other way to do this. A
-- counter is O(1) instead of O(files), but it has to be maintained by every
-- path that creates, trashes, restores, purges or moves a file — and "a rule
-- that some paths apply and others do not" is the defect this codebase has
-- produced four separate times already. A counter that drifts silently blocks
-- uploads or silently grants free storage, and nothing would notice. The scan
-- is honest and, once index-only, fast enough for a long time.
CREATE INDEX IF NOT EXISTS idx_files_folder_size_live
	ON files (folder_id) INCLUDE (size_bytes)
	WHERE deleted_at IS NULL;

-- ── The retention sweep ─────────────────────────────────────────────────────
-- idx_folders_trashed led on project_id, but the sweep that finds trash past
-- its retention window filters on deleted_at alone — it is instance-wide, not
-- per project. A leading column the query does not constrain cannot be used for
-- a range scan, so the sweep read the whole partial index every pass.
--
-- deleted_at leads now, and project_id follows it so the per-project trash
-- listing still gets both columns from the index.
DROP INDEX IF EXISTS idx_folders_trashed;
CREATE INDEX idx_folders_trashed
	ON folders (deleted_at, project_id)
	WHERE deleted_at IS NOT NULL;

-- ── Storage location immutability ───────────────────────────────────────────
-- HoldsData asks "does any project on this backend hold data", which decides
-- whether a location's identity may still be edited. It short-circuits when the
-- answer is yes, but has to exhaust the scan to prove a no — which is the
-- common case on a settings page, and the case where being wrong lets someone
-- repoint a location that is in use.
CREATE INDEX IF NOT EXISTS idx_projects_storage_backend
	ON projects (storage_backend);

-- ── Expiry ──────────────────────────────────────────────────────────────────
-- The reaper looks for files whose TTL has passed and that are not already in
-- the trash. idx_files_expires_at covers the first half; adding the soft-delete
-- predicate keeps trashed rows out of the index entirely, so it stops growing
-- with the trash and the reaper stops walking entries it will always skip.
DROP INDEX IF EXISTS idx_files_expires_at;
CREATE INDEX idx_files_expires_at
	ON files (expires_at)
	WHERE expires_at IS NOT NULL AND deleted_at IS NULL;
