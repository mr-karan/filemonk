-- A durable queue for object deletions, with a delay before they happen.
--
-- Two problems, one mechanism.
--
-- The first is the backup. backup.sh dumps the database and then mirrors the
-- objects, in that order and deliberately: an object written after the dump is
-- invisible to the restored database, which is a leaked object the reconciler
-- reports. But that ordering only protects *additions*. An object deleted
-- during the mirror was in the dump and is not in the copy, so restoring gives
-- back a file that lists and will not open — the exact outcome the ordering was
-- chosen to avoid, arriving through the other door. Purges run continuously:
-- the trash reaper every fifteen minutes, and any administrator emptying trash.
--
-- The second is that deletions were fire-and-forget goroutines. A process that
-- stopped mid-flight lost both the deletes and the log lines naming what it had
-- failed to delete — orphaned objects with no record they ever existed.
--
-- Queuing solves both. The rows are committed with the purge, so a shutdown
-- loses nothing; and delete_after holds the object beyond any reasonable backup
-- window, so a restore from a dump taken before the purge still finds its
-- bytes.
CREATE TABLE pending_object_deletions (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	storage_key     TEXT NOT NULL,
	-- Which backend holds it. A project may be gone by the time this runs, so
	-- the backend travels with the row rather than being looked up.
	storage_backend TEXT NOT NULL,
	-- delete_after is when the object may be removed, not when it was
	-- unreferenced. Nothing reads it before then.
	delete_after    TIMESTAMPTZ NOT NULL,
	attempts        INT NOT NULL DEFAULT 0,
	last_error      TEXT,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- The reaper's only query: what is due. Partial on nothing, because every row
-- here is pending by definition and the table drains.
CREATE INDEX idx_pending_object_deletions_due
	ON pending_object_deletions (delete_after);

-- The same object can be queued twice — a retried purge, or a key that was
-- superseded and then purged. Deleting an absent object is not an error, but
-- there is no reason to try twice.
CREATE UNIQUE INDEX idx_pending_object_deletions_key
	ON pending_object_deletions (storage_backend, storage_key);
