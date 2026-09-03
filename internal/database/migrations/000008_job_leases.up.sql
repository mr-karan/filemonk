-- A running job is held by a lease, not by a status flag.
--
-- Locking a job set status = 'running' and nothing else. Releasing it happened
-- in the success and failure paths, which both require the process to still be
-- alive: a server killed mid-job — OOM, SIGKILL, node eviction — left the row
-- reading 'running' with nobody running it, and the lock is only ever taken
-- from 'idle'. That job then never ran again, on any instance, with no error
-- recorded and no metric moved. The TTL reaper and the storage reconciler are
-- the two jobs this silently switches off, which are exactly the two that keep
-- storage from growing without bound.
--
-- The lease expires, so a dead holder's claim lapses and the next scheduler
-- tick picks the job up. The owner is recorded so a takeover can be logged as
-- what it is — evidence that an instance died mid-job — rather than passing
-- unnoticed.
ALTER TABLE background_jobs
    ADD COLUMN lease_owner      UUID,
    ADD COLUMN lease_expires_at TIMESTAMPTZ;

-- Jobs already marked 'running' when this migration lands. Without something
-- here, an upgrade inherits every job stuck by the old scheme and never runs
-- them again.
--
-- Clearing them to 'idle' is the wrong something. This migration runs during a
-- rolling upgrade, while old instances are still up: one of them may be halfway
-- through the very job being reset, and a new instance would see a free job and
-- start a second copy — two TTL reapers deleting the same files, which is the
-- outcome the lease exists to prevent.
--
-- A short lease instead. Nobody owns it, so nothing renews it: an old instance
-- gets a grace period to finish, and once the lease lapses the next scheduler
-- tick takes the job over and logs it as the takeover it is.
UPDATE background_jobs
SET lease_owner = gen_random_uuid(),
    lease_expires_at = NOW() + INTERVAL '5 minutes'
WHERE status = 'running';
