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
| Multipart uploads | Yes | No |
| Presigned URLs | Yes, and they expire | Only with a `base_url`, and they never expire |

The deployment picks one backend (`s3` or `local`) with
`storage.default_backend`, and every project created on that instance uses it.
Project APIs and pages cannot override the choice: changing a project record
without first copying every object would strand its files. Both backends
implement the same interface: put, get, delete, exists, copy, and ranged reads.

Ranged reads are why seeking in a large file is cheap. `RangeSeeker` adapts a
backend's range support into a `ReadSeeker` that fetches **8 MiB windows** on
demand: a client that seeks to the middle of a video, or macOS Finder reading a
header to identify a file, pulls one bounded request per seek rather than every
byte from the start. Straight-through downloads chain the windows without
re-requesting.

### The local location exists even when nothing uses it

A local location is seeded into `storage_locations` on first boot whether or
not anything will store there. If its directory is not writable the backend is
logged and left unregistered. The server still starts. This is deliberate: an
S3-only deployment, the normal production shape, should not crash-loop on a
directory it never touches. The guard rails are elsewhere: startup refuses to
run if any *existing project* names an unregistered backend, and project
creation rejects one with a clear message.

```bash
FILEMONK_STORAGE__LOCAL__ROOT_DIR=/var/lib/filemonk/files
```

Set it to a writable path even for S3-only deployments, so the seeded row
describes something real.

---

## 2. Locations: the database is authoritative

On first boot the `storage` section of the config file seeds the
`storage_locations` table. **From then on the database is authoritative and the
file is ignored**: bucket, endpoint, root and addressing are edited in the
admin UI, and a mismatch between the two is logged with "the database wins".

### Frozen once the location holds data

Five fields are the location's identity: **type, endpoint, bucket, root,
addressing**. Once a file or an in-flight upload lives on the location, the
service refuses to change any of them. Two reasons, both in the code:

- A stored credential is sealed against those exact values. Editing the
  identity behind its back makes the ciphertext fail to decrypt rather than
  quietly point a credential at a store it was never issued for.
- Repointing a location that holds files orphans everything in it. Moving data
  between locations is real machinery and it does not exist yet; until it does
  the honest answer is "create a new location".

Region and the public endpoint stay editable: a bucket does not stop being the
same bucket because it is reached by a different browser-facing hostname.

### Credential modes

| Mode | Meaning |
|---|---|
| `external` | The credential comes from outside the database: the AWS default chain (environment, IRSA, instance profile) or the static keys in the config file. |
| `stored` | An access key pair entered in the admin UI, sealed with AES-256-GCM under `settings.encryption_key` and bound to the location's identity. |

A location in `external` mode has no row in `storage_credentials`. Switching
modes deletes or writes the row in the same transaction, so there is exactly
one live source and the location says which it is. Every credential change is
probed against the live store (a real put/get/delete round trip) before it is
saved, and audited in the same transaction.

!!! note
    Losing `settings.encryption_key` while any location is in `stored` mode
    stops the server booting. Back the key up separately from the database, and
    see [Deployment](../deployment.md) for rotation and recovery.

---

## 3. Content integrity

Every upload path, TUS, WebDAV, share upload, anonymous drop, hashes the
bytes it receives and stores the SHA-256 digest on the file row.

The reconciler is what compares that digest to anything. Every 30 minutes it
runs three passes:

1. **Missing objects.** The 500 most recently created live files are checked
   with a HEAD against their backend. A row whose object is gone is a file
   that lists and will not download.
2. **Stalled uploads.** Sessions with no progress for 24 hours, and, logged
   separately and more loudly, sessions stuck in `finalizing` for more than
   15 minutes, whose bytes are already paid for with no row referencing them.
3. **Checksum sampling.** Ten objects are re-read and hashed against their
   recorded digest.

### Sampling, not sweeping

The checksum pass picks **10 random files** per run, skipping anything larger
than **64 MiB** and anything uploaded in the last 15 minutes. At one pass every
half hour that is a few hundred files a day, enough to catch corruption long
before someone opens the file, without the egress bill a full sweep would run
up on S3.

### A mismatch is reported, never repaired

When the bytes no longer hash to the recorded digest, the job logs the file,
the recorded digest and the actual one, and exports
`filemonk_reconciler_checksum_mismatches`. It does not overwrite either side,
because **the correct bytes are not available to the job**, and destroying
either copy would remove the evidence a restore needs. Recovery is an operator
decision: restore the file from a backup, or accept the loss.

`FilemonkChecksumMismatch` (critical, in `deploy/prometheus/alerts.yml`) fires
on it. The file downloads, lists and looks healthy at every other layer. The
alert is the only thing that says otherwise.

The same rule governs the whole job: it detects and reports, it never deletes.
An object that looks orphaned may belong to an upload still in flight.

---

## 4. What a lifetime is

Two windows, and they stack.

- A file's **TTL** decides when it stops being live. Reaching it moves the file
  **to the trash**, not to oblivion.
- `trash_retention_days` then decides how long it stays recoverable.

A 7-day TTL with 30-day retention keeps the bytes for 37 days. The retention
window is the undo, not part of the lifetime.

### TTL precedence, resolved in one place

`LimitsService.ExpiresAt` is the only code that decides when a new file
expires. Most specific wins:

1. The per-upload TTL, if the upload carried one
2. The nearest ancestor folder's `default_ttl_days`
3. The project's effective default: the project's own override, else the
   owning team's policy (where several teams apply, the **most restrictive**
   wins), else the instance-wide `default_ttl_days`

An explicit **0 anywhere in the chain means "keep indefinitely"** and stops
the search. The value is stamped on the file row once, at creation; changing
a folder or team policy later affects only files uploaded afterwards.

Every entrance calls the same method. It used to be four copies, one per
upload path, and they drifted exactly as you would expect: one of them kept
reading the instance setting after teams learned about retention, so files
dropped through a public link ignored the policy their team had set.

### The cost of `trash_retention_days: 0`

Zero keeps the trash **forever**, which also means expired files are never
reclaimed. Worth knowing before turning it off on an instance that relies on
TTLs to control storage. The default is 30 days.

### WebDAV overwrites keep the previous version

Saving over a file from a mounted drive is the one write that would otherwise
be a deletion with no undo. The replacement goes to a fresh key, the row is
repointed, and the **previous version is archived as a trash entry** pointing
at the old object, so an editor that writes a truncated file is recoverable,
and purging that entry is what finally removes the bytes. Restore gives it a
free name beside the current version (`report (2).pdf`).

Archived copies do not count against the project's quota, but they cost one
stored copy per save until retention expires.

---

## 5. Deletion is queued, not immediate

Purging a file, emptying the trash by hand, or the retention sweep reaching
it, does not remove its bytes. It deletes the rows, collects every storage
key left unreferenced, and queues them in `pending_object_deletions` with a
due time **2 hours** out (`repository.ObjectDeletionGrace`).

The object reaper then runs every 5 minutes and deletes up to 500 due items.
It is **the only thing in the system that removes bytes from storage**:

- It deletes through the backend the queue entry names, never a fallback.
  Deleting a key from the wrong store would report success while leaving the
  real object in place forever.
- A failed deletion is retried after 15 minutes, with the attempt count and
  last error on the row, so a storage outage becomes a visible backlog rather
  than a permanently orphaned object.
- Deleting an object that is already absent counts as success, so a crash
  between the delete and the queue cleanup self-heals on the next pass.

### Why the grace period exists

`backup.sh` dumps the database and *then* copies the objects. An object
deleted between those two steps was in the dump and is missing from the copy,
so a restore hands back a file that lists and will not open. Holding the bytes
for longer than any backup takes means a dump can always find what it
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

**`presign_expiry`** controls their lifetime: default **1 hour**, hard-capped
at **7 days**. The cap is not ours to lift; it is the ceiling SigV4 puts on
`X-Amz-Expires`. Signing a longer lifetime *succeeds*; S3 then rejects the URL
when someone clicks it, so the misconfiguration surfaces as a broken download
rather than a startup error.

### `public_endpoint` vs `endpoint`

`endpoint` is where *this process* reaches the store. `public_endpoint` is
where a *browser* does, when that differs. The usual case is MinIO as a
container on a private network: the server talks to `http://minio:9000`, a
name only Docker can resolve, and a URL signed against it is useless the
moment it leaves the process.

SigV4 signs the `Host` header, so the URL cannot be rewritten after the fact.
It has to be signed against the host the browser will actually send. The
backend therefore keeps a second presign client built against the public
endpoint. Leave it empty when both paths reach the same host.

### Local presigned URLs never expire

The local backend's "presigned URL" is a static path under a configured base
URL, with no way to revoke or time-limit it. It reports this honestly
(`PresignedURLsExpire()` is false), and callers check that answer before
redirecting for content that must stop being reachable. A share link expiry,
a revocation or the kill switch are all consulted again only if the bytes are
streamed through the server, which is what happens.
