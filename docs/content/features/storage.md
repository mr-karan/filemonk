---
title: Storage & retention
---

# Storage & retention

Where FileMonk's bytes live, how long they are kept, and how the system finds
out when the two disagree.

Three background jobs do the moving: the TTL reaper, the object reaper and
the reconciler. Their schedules are fixed in the binary:

| Job | Runs | What it does |
|---|---|---|
| `ttl_reaper` | every 15 min | Moves expired files to the trash, empties trash past retention |
| `object_reaper` | every 5 min | Deletes object bytes whose grace period has passed |
| `storage_reconciler` | every 30 min | Reports files whose object is missing, stalled uploads, checksum mismatches |

---

## 1. Two backends

| | S3-compatible | Local filesystem |
|---|---|---|
| Works with | AWS S3, Cloudflare R2, MinIO, anything speaking the S3 API | A directory on the server |
| Fits when | More than one server, or the files matter | Single box, simplest possible deployment |
| Presigned URLs | Yes, and they expire | Downloads stream through FileMonk |

The deployment picks one backend, `s3` or `local`, with
`storage.default_backend`. Every project created on that instance uses it.
Project APIs and pages cannot override the choice. Changing a project record
without first copying every object would strand its files. Both backends
implement the same interface: put, get, delete, exists, copy, and ranged reads.

Ranged reads are why seeking in a large file is cheap. `RangeSeeker` adapts a
backend's range support into a `ReadSeeker` that fetches **8 MiB windows** on
demand. A client seeking to the middle of a video pulls one bounded request
per seek. So does macOS Finder reading a file's header to identify it. Neither
pulls every byte from the start. Straight-through downloads chain the windows
without re-requesting.

### The local location exists even when nothing uses it

A local location is seeded into `storage_locations` on first boot whether or
not anything will store there. If its directory is not writable the backend is
logged and left unregistered. The server still starts. This is deliberate: an
S3-only deployment, the normal production shape, should not crash-loop on a
directory it never touches. The guard rails are elsewhere. Startup refuses to
run if any *existing project* names an unregistered backend. Project creation
also rejects one, with a clear message.

```bash
FILEMONK_STORAGE__LOCAL__ROOT_DIR=/var/lib/filemonk/files
```

Set it to a writable path even for S3-only deployments, so the seeded row
describes something real.

---

## 2. Locations: the database is authoritative

FileMonk keeps at most **one active storage location per backend type**
(`local` and `s3`), enforced by a unique index on `storage_locations (type)
WHERE state = 'active'`. On first boot the `storage` section of the config
file seeds the `storage_locations` table. **From then on, the database is
authoritative and the file is ignored.** Bucket, endpoint, root, and
addressing are edited in the admin UI. A mismatch between the two is logged
with "the database wins". Creating a location in the admin UI adds a backend
type that has no active location yet and registers the backend immediately
without a restart.

### Frozen once the location holds data

Five fields are the location's identity: **type, endpoint, bucket, root,
addressing**. Once a file or an in-flight upload lives on the location, the
service refuses to change any of them. Two reasons, both in the code:

- A stored credential is sealed against those exact values. Editing the
  identity behind its back makes the ciphertext fail to decrypt. That is safer
  than quietly pointing a credential at a store it was never issued for.
- Repointing a location that holds files orphans everything in it. Because
  FileMonk keeps one active location per backend type and does not migrate
  objects between buckets or directories automatically, moving an existing
  store requires migrating the objects and updating the database outside the
  UI.

Region and the public endpoint stay editable. A bucket does not stop being the
same bucket because it is reached by a different browser-facing hostname.

### Credential modes

| Mode | Meaning |
|---|---|
| `external` | The credential comes from outside the database: the AWS default chain (environment, IRSA, instance profile) or the static keys in the config file. |
| `stored` | An access key pair entered in the admin UI, sealed with AES-256-GCM under `settings.encryption_key` and bound to the location's identity. |

A location in `external` mode has no row in `storage_credentials`. Switching
modes deletes or writes the row in the same transaction. That keeps exactly
one live source, and the location says which it is. Every credential change is
probed against the live store (a real put/get/delete round trip) before it is
saved. It is audited in the same transaction.

!!! note
    Losing `settings.encryption_key` while any location is in `stored` mode
    stops the server booting. Back the key up separately from the database, and
    see [Deployment](../deployment.md) for rotation and recovery.

---

## 3. Content integrity

Every upload path, TUS, WebDAV, share upload, anonymous drop, hashes the
bytes it receives and stores the SHA-256 digest on the file row.

The reconciler is what compares that digest to anything. Every 30 minutes it
runs three passes, tracking its position in `reconciliation_cursors` ordered
by `(content_created_at, id)` so replaced content gets the same 15-minute
grace period as new files:

1. **Missing objects.** Up to **500** live files and retained versions per
   pass (older than 15 minutes) are checked with `Exists` against their
   backend. A row whose object is gone is a file that lists and will not
   download.
2. **Stalled uploads.** Sessions with no progress for 24 hours. A separate,
   louder warning covers sessions that have received every byte
   (`offset_bytes` equals `size_bytes`) but sat unfinished for more than
   15 minutes past that point. Their bytes are already paid for, with no file
   row referencing them.
3. **Checksum verification.** Up to **10** objects per pass (older than
   15 minutes and at most **64 MiB**) are re-read and hashed against their
   recorded digest.

### Batched cursor scans, not full sweeps

Each checksum pass reads **10 files** in content creation order, saves its
cursor, and resumes from there on the next pass. At one pass every half hour,
every eligible file is verified over time while bounding S3 egress per pass.
Findings accumulate across batches and stay reported on the metrics until a
clean full pass completes.

### A mismatch is reported, never repaired

When the bytes no longer hash to the recorded digest, the job logs the file,
the recorded digest and the actual one, and exports
`filemonk_reconciler_checksum_mismatches`. It does not overwrite either side,
because **the correct bytes are not available to the job**. Destroying either
copy would remove the evidence a restore needs. Recovery is an operator
decision: restore the file from a backup, or accept the loss.

`FilemonkChecksumMismatch` (critical, in `deploy/prometheus/alerts.yml`) fires
on it. The file downloads, lists and looks healthy at every other layer. The
alert is the only thing that says otherwise.

The same rule governs the whole job. It detects and reports, and it never
deletes. An object that looks orphaned may belong to an upload still in
flight.

---

## 4. What a lifetime is

Two windows, and they stack.

- A file's **TTL** decides when it stops being live. Reaching it moves the file
  **to the trash**, not to oblivion.
- `trash_retention_days` then decides how long it stays recoverable.

A 7-day TTL with 30-day retention keeps the bytes for 37 days. The retention
window is the undo, not part of the lifetime.

### How FileMonk chooses a file lifetime

FileMonk checks the upload first, then the nearest folder default, then the
project's effective default. When several teams apply to a project, the
shortest team default wins. When no team supplies a default, FileMonk uses the
instance's `default_ttl_days`.

An administrator can set `max_ttl_days` under **Administration > Settings >
Files**. A positive value caps new files and new versions. FileMonk uses the
cap when an inherited lifetime is unset, zero, or above the cap. Explicit
file lifetimes of zero or above the cap return HTTP 400, as do requests to
clear a file's expiry. You can still clear a folder or team override to
inherit its lifetime.

- TUS accepts `ttl_days` in `Upload-Metadata`.
- Project uploads accept a `ttl_days` multipart field.
- Shared-folder and public drop uploads always inherit a lifetime.
- WebDAV `PUT` and `COPY` accept the `X-File-TTL-Days` header.

Omit the field to inherit a lifetime. With the cap off, use `clear_ttl=true`
in TUS metadata or the project upload form, or send `X-File-Clear-TTL: true` over
WebDAV to create a file that stays live indefinitely. Cap changes take effect
for TUS uploads when they publish, including uploads that started before the
change.

Versions share the expiry of their file. With the cap on, publishing a version
shortens an expiry above the cap or assigns an expiry to a file without one.
An explicit lifetime on a version upload can shorten the expiry further. Restoring a file from trash preserves a
future expiry within the cap and gives other restored files the capped
lifetime.

### Personal workspace limits

In **Administration > Settings > Files**, set a quota and default lifetime
for each personal workspace. `personal_quota_bytes` applies per workspace,
with current files and retained versions counting toward the quota. A zero
quota allows unlimited storage. Individual uploads use the instance's
maximum file size.

The default `personal_default_ttl_days` applies when the upload and folder
supply no lifetime. A positive default must fit the instance
`max_ttl_days` when personal workspaces are enabled. With an active cap, a
zero default uses the cap, and inherited lifetimes are clamped to the cap.
Without a cap, a zero default keeps files indefinitely. Existing workspaces
continue to use these limits when creation is turned off.

Deleting a personal workspace moves its files to trash. The project row is
removed when the trash reaper purges the workspace. A zero
`trash_retention_days` keeps the workspace in trash indefinitely.

### Apply the cap to existing files

After you save a cap, **Administration > Settings > Files** estimates the number
and current size of affected files by project. Select **Apply to existing
files** to queue a job. The job shortens live file lifetimes that extend past
the deadline and assigns that deadline to live files with no expiry. The
deadline is set when you queue the job. Files in trash are skipped. The audit
log records who queued the job, the cap, and the number of files updated.

The regular TTL reaper moves those files to trash when they expire. Trash
retention then determines when FileMonk deletes them permanently.

### The cost of `trash_retention_days: 0`

Zero keeps the trash **forever**, which also means expired files are never
reclaimed. Worth knowing before turning it off on an instance that relies on
TTLs to control storage. The default is 30 days.

### WebDAV overwrites publish a new version

Saving over a file from a mounted drive is the one write that would otherwise
be a deletion with no undo. The replacement goes to a fresh storage key, and
the file's previous content becomes an immutable entry in `file_revisions`,
not a trash entry. An editor that writes a truncated file can recover from
that entry, the same as from any other retained version. Retained versions of
a live file count toward the project's quota, the same as the live file
itself. See [File version history](versions.md) for how many versions are
kept, how restoring an old version works, and how quota, retention and the
reconciler treat retained versions.

Trash restores still resolve name collisions on their own: restoring a
trashed file whose name is taken gives it a free name beside the current
version (`report (1).pdf`).

---

## 5. Deletion is queued, not immediate

Purging a file, emptying the trash by hand, or the retention sweep reaching
it, does not remove its bytes. It deletes the rows, collects every storage
key left unreferenced, and queues them in `pending_object_deletions` with a
due time **2 hours** out (returned by the `object_deletion_grace()` SQL
function).

The object reaper then runs every 5 minutes and deletes due items in batches
of 500 within a one-minute pass budget, draining past failing entries instead
of stalling on them. It is **the only thing in the system that removes bytes
from storage**:

- It deletes through the backend the queue entry names, never a fallback.
  Deleting a key from the wrong store would report success while leaving the
  real object in place forever.
- A failed deletion is retried after 15 minutes, with the attempt count and
  last error on the row. That way a storage outage becomes a visible backlog,
  not a permanently orphaned object.
- Deleting an object that is already absent counts as success, so a crash
  between the delete and the queue cleanup self-heals on the next pass.

### Why the grace period exists

`backup.sh` dumps the database and *then* copies the objects. An object
deleted between those two steps was in the dump and is missing from the copy.
A restore then hands back a file that lists but will not open. Holding the
bytes for longer than any backup takes means a dump can always find what it
references.

!!! warning
    If your backup takes longer than two hours, raise the grace period. The
    failure it prevents is silent and only appears on the day someone needs
    the restore. See [Backups & Restore Drills](../operations/backups.md).

### Watch the queue

`filemonk_pending_object_deletions` is a gauge, refreshed after every reaper
pass. A small steady number is the queue working. A number that only grows
means the reaper cannot reach the object store, and every entry is storage
being paid for. `FilemonkObjectDeletionsNotDraining` alerts when it holds
above 1000 for an hour.

---

## 6. Presigned URLs

Downloads from S3 can be served as presigned GET URLs. The browser fetches
straight from the bucket and the bytes never pass through the server.

File downloads use two-minute URLs. The download code in
`internal/files/download.go` sets their lifetime. The URL needs to stay
valid long enough for the browser to follow the redirect.

### `public_endpoint` vs `endpoint`

`endpoint` is where *this process* reaches the store. `public_endpoint` is
where a *browser* does, when that differs. The usual case is SeaweedFS as a
container on a private network. The server talks to `http://seaweedfs:9000`,
a name only Docker can resolve. A URL signed against it is useless the moment
it leaves the process.

SigV4 signs the `Host` header, so the URL cannot be rewritten after the fact.
It has to be signed against the host the browser will actually send. The
backend therefore keeps a second presign client built against the public
endpoint. Leave it empty when both paths reach the same host.

### Local storage always streams

The local backend does not support presigned URLs (`PresignedURLsExpire()` is
`false` and `GetPresignedURL` returns an error). Callers check
`CanExpirePresignedURLs` before redirecting, so local downloads always stream
through FileMonk. Share link expiry, revocation, and kill switches are
therefore enforced on every local request.
