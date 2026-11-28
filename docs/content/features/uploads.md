---
title: Uploads
---

# Uploads

How bytes get into FileMonk, and what the server promises while they are in
flight.

There are four doors. The browser and resumable API clients use TUS sessions,
which is what this page focuses on. Project API automation can also send a
single-request `multipart/form-data` upload to
`POST /api/v1/projects/{slug}/files` (with `file`, optional `folder_id`, and
optional `conflict_policy`). A mounted drive uses WebDAV `PUT`, covered in
[WebDAV](../api/webdav.md). Shared folder grants and public drop links accept a
single `multipart/form-data` request; the last section covers how public drops
differ.

The common thread is a shared design. An upload is a distributed transaction
between a client, a Postgres row, and an object store. Every rule below exists
because some part of that trio can fail after the others have committed.

An administrator can also restrict new filenames to an extension allowlist in
Administration → Settings → Files. The empty default is unrestricted. FileMonk
matches an active list case-insensitively against complete suffixes, not MIME
type or file contents. The check applies to TUS creation and every later
chunk. If the policy changes while a session is paused, its next `PATCH` gets
`415` without advancing the offset.

---

## The protocol

FileMonk implements TUS 1.0.0 with `creation`, `termination`, and (when enabled)
`expiration` under
`/api/v1/projects/{slug}/upload/`. Every request requires `file.upload`.
A read-only personal access token receives `403` for every method, including
`HEAD` and `OPTIONS`.

| Request | Purpose |
|---|---|
| `OPTIONS /upload/` | Discover the supported TUS version, extensions, and maximum file size. |
| `POST /upload/` | Create a session. Sends `Upload-Length` and `Upload-Metadata`. |
| `HEAD /upload/{id}` | Recover the current offset after an interruption. |
| `PATCH /upload/{id}` | Send one chunk at the offset the server last reported. |
| `DELETE /upload/{id}` | Cancel and discard everything the session holds. |

Except for `OPTIONS`, requests must carry `Tus-Resumable: 1.0.0`. A missing
header or another version receives `412 Precondition Failed`. TUS responses
include the version header and disable caching. `OPTIONS` advertises the
project's effective maximum file size as `Tus-Max-Size` when a limit is
configured. Session operations require both current upload permission and the
original uploader's identity. Knowing another uploader's session ID does not
grant access.

A minimal exchange:

```bash
# 1. Create the session
curl -X POST https://files.example.com/api/v1/projects/marketing/upload/ \
  -H "Authorization: Bearer $TOKEN" \
  -H "Tus-Resumable: 1.0.0" \
  -H "Upload-Length: 10485760" \
  -H "Upload-Metadata: filename $(echo -n 'launch.mp4' | base64), \
folder_id $(echo -n '<folder-uuid>' | base64), \
content_type $(echo -n 'video/mp4' | base64)"
# → 201 Created
#   Location: /api/v1/projects/marketing/upload/<upload-uuid>

# 2. Send chunks, each at the offset the last response reported
curl -X PATCH https://files.example.com/api/v1/projects/marketing/upload/<upload-uuid> \
  -H "Authorization: Bearer $TOKEN" \
  -H "Tus-Resumable: 1.0.0" \
  -H "Upload-Offset: 0" \
  -H "Content-Type: application/offset+octet-stream" \
  --data-binary @chunk0.bin
# → 204 No Content, Upload-Offset: 5242880

# 3. After a crash, ask where to resume
curl -I -X HEAD https://files.example.com/api/v1/projects/marketing/upload/<upload-uuid> \
  -H "Authorization: Bearer $TOKEN" \
  -H "Tus-Resumable: 1.0.0"
# → 200 OK, Upload-Offset: 5242880, Upload-Length: 10485760
```

Once the last byte lands, the server assembles and publishes the file in the
background. A response that arrives within ten seconds of that finishing
carries the created file's ID in `X-File-Id`. Otherwise, the final `PATCH`
returns only `Upload-Offset: <size>`, and the client polls `HEAD` until
`X-File-Id` appears. The browser client polls every two seconds. For seven
days after completion, `HEAD` on the same upload URL returns the full offset,
length, and file ID, so a lost final response never requires another upload.

---

## Creating a session

`Upload-Metadata` is a comma-separated list of `key base64(value)` pairs. The
keys FileMonk reads:

| Key | Meaning |
|---|---|
| `filename` | Required. FileMonk strips any path components to the basename. A name that is empty or only traversal after that is a `400`. |
| `folder_id` | Target folder UUID. Omitted means the project's root folder. A folder from another project is a `400`. |
| `content_type` | MIME type. FileMonk accepts the conventional TUS key `filetype` as a fallback. Anything else lands as `application/octet-stream`. |
| `ttl_days` | Per-upload expiry, a positive number. |
| `clear_ttl` | `true` means keep this file indefinitely, overriding any folder or project default. |
| `conflict_policy` | `error` by default, `skip`, `keep_both`, or `replace`. Stored for the lifetime of the session. `replace` also needs `replace_file_id` and `expected_revision_id`. See [Versions](versions.md). |

FileMonk checks these limits before the session exists:

- **File size** (`413`): resolved per project. A team's ceiling overrides the
  instance setting in either direction, so a project can allow more or less
  than the instance default.
- **Storage quota** (`507`): used bytes plus the declared length against the
  project's quota. A quota that cannot be *read* is a `500`, not a pass.
  Admitting the upload on a database hiccup would turn the hiccup into an
  unenforced quota.
- **File extension policy** (`415`): when enabled, the filename must end in a
  configured extension. The response code is `file_type_not_allowed`. An empty
  extension list disables this check exactly as older installations expect.

New sessions stage data in the configured storage backend. S3 uploads do not
require a full-file local scratch area. Local uploads use the configured
storage root rather than the operating system's temporary directory.

### Empty files

FileMonk publishes an `Upload-Length: 0` upload at creation time: the file
row, the empty object, and the checksum of nothing. There is nothing to send.
The completion receipt lets `HEAD` confirm this result just as it does for a
nonempty file.

---

## Sending chunks

A `PATCH` must carry `Upload-Offset` exactly equal to the session's current
offset and `Content-Type: application/offset+octet-stream`. New sessions accept
arbitrary PATCH sizes, including empty bodies and unknown-length streams.
The configured browser chunk size does not constrain storage block boundaries.

| Condition | Status |
|---|---|
| Offset does not match the session | `409`, recover with `HEAD` |
| Wrong content type | `415` |
| Declared chunk would pass the end of the file | `413` |
| Interrupted body or a declared length that does not match the body | `400`, recover with `HEAD` |

Success is `204 No Content` with the new `Upload-Offset`.

---

## One writer at a time

Two mechanisms guard a session, and they answer different questions.

**The lease** answers "who is allowed to write right now". Each `PATCH` takes
a lease on the session, held for the duration of the chunk and expiring after
5 minutes. A second `PATCH` while one is in flight gets `409 another request
is writing to this upload`. Busy is worth retrying. A session that no longer
exists reports `404`, which is not.

**The offset compare-and-swap** answers "may this request commit its result".
Bytes reach storage *before* the database writes the offset, so a lease can expire
mid-chunk and another request can take over while the first is still running.
When the first finally tries to record its progress, the swap from its stale
offset fails and the client sees `409 upload offset changed`. Re-read the
offset with `HEAD` and resume from it. The takeover's result stands. The
loser's does not.

For a client this rule always holds. Any `409` means call `HEAD` first, then
decide. The `HEAD` response tells you whether to resume from a new offset,
restart from zero, or give up because the session is gone.

---

## Interruption and resume

The offset and checksum state live in PostgreSQL. The bytes live in immutable
storage objects, grouped into blocks of at most 5 MiB. A short PATCH replaces
the current tail with a new immutable object. The database records a block
before its write starts, then advances the offset only after storage confirms
the write. A lease-fenced transaction selects which block belongs to the
acknowledged prefix. An expired writer cannot overwrite another writer's bytes.

Local writes sync file contents and directory entries before acknowledging
progress. Multiple local-backend replicas need access to the same durable
storage root. S3-backed replicas use the same bucket and database.

### Browser folder uploads and session renewal

In a project folder, users with both `file.upload` and `folder.create`
permissions can upload a directory tree with **Upload folder** or by dropping
folders onto the listing. The browser traverses subdirectories, creates missing
folders in order (reusing existing folders on `409`), and then queues each file
through the normal TUS upload queue.

Long browser transfers do not abort when the 15-minute `fm_session` cookie
expires. On a `401` with `X-FileMonk-Session: expired`, the browser calls
`POST /api/v1/auth/session` to rotate `fm_refresh` into a new session pair and
retries the chunk or request once.

### Browser reload recovery

The project browser saves session metadata scoped to the signed-in user,
project, and folder. It stores the URL, filename, size, modification time, and
a fingerprint, but no credentials or file contents.

After an interruption or reload, reselect the original file in the upload
panel. FileMonk hashes every byte in bounded buffers before accepting the file,
then asks the server for the offset. A different file cannot silently replace
the remainder of an upload. A browser lock prevents two tabs from writing the
same saved transfer. This needs a current browser over HTTPS or localhost.

**Pause** retains the session. **Cancel** terminates it and removes the saved
metadata after the server confirms cancellation. Network errors retain the
session for retry. Logout clears browser recovery metadata. Expired or missing
sessions require a new upload. If browser storage is unavailable, the upload
panel warns that reload recovery is unavailable.

Sessions live 24 hours without progress. `HEAD` and
`PATCH` check inline and return `404 upload expired` (after cleaning up). The
`upload_cleanup` background job runs every five minutes (`0 */5 * * * *`) to
remove expired sessions and expired completion receipts.
Active sessions advertise their expiry in `Upload-Expires`. Checking an offset
or acquiring a lease does not count as progress and does not extend expiry.

The staging migration ends sessions from the earlier scratch-file and S3
multipart pipelines. Clients start those uploads again.

---

## Finalization

After the client stages all blocks, FileMonk streams them into a new final
object and checks its SHA-256 digest against the persisted checksum state.
Publication runs in the background under the upload lease, detached from the
request that completed the upload, so a closed connection or a client timeout
cannot abort it. One publication runs for at most an hour. Each publication
attempt has a distinct object key, so an expired writer cannot damage a file
published by another request. FileMonk checks name conflicts and quota before
assembly, so it does not assemble a doomed upload again on every retry.

```mermaid
stateDiagram-v2
    [*] --> uploading: POST creates session
    uploading --> uploading: chunk lands (offset CAS)
    uploading --> publishing: all blocks stored, background publication starts
    publishing --> published: object verified and publication committed
    publishing --> publishing: HEAD reports the offset while publication runs, or restarts it after a crash
    published --> [*]: completion receipt retained
```

The quota transaction checks the upload lease, inserts the file and completion
receipt, and removes the session. If publication fails after all bytes arrive,
`HEAD` retries publication before returning a successful full-size offset. The
retry requires the same writable credentials and upload permission as `PATCH`.
It returns an error if the file still cannot be published. No retransmission is
needed after all blocks have reached storage.

Staging trades storage I/O for recovery. Publication reads the staged data and
writes the final object. Staged data and replaced tails remain during the
existing two-hour object-deletion grace period. Plan for this temporary storage
overhead in addition to the published file's size.

### Duplicate names

The project browser's **On conflict** control defaults to **Replace existing**
for members who may delete files, since a replacement keeps the previous
version, and to **Keep both** for everyone else. **Skip existing** is the third
choice. The batch choice applies to uploads that have not started. Queued rows
can override it. Skipped and renamed outcomes stay visible until the user
clears them or refreshes the listing. The browser shows the server's planned
destination name while the upload runs and the actual name when it completes.

API clients select `conflict_policy` in TUS metadata:

- `error`, the API default, returns `409` with code `filename_conflict` if the
  name exists at publication. Clear the conflict and retry with `HEAD`.
- `skip` returns `409` with code `upload_skipped`. An existing conflict found
  during creation creates no upload session. A conflict found during publication
  leaves the session available for explicit `DELETE`. The browser cancels it.
- `keep_both` chooses the first available numbered name, such as
  `report (1).tar.gz`. The counter goes before the extension, which starts at
  the last dot except for `.tar.*` compounds, so `v1.2.3-notes.txt` becomes
  `v1.2.3-notes (1).txt`. Trash restores number colliding names the same way.
  The search checks up to 1,000 numbered candidates and returns
  `filename_conflict` if none is free.

Both files and folders count as conflicts, on every write path: upload, file
rename and move, folder creation, rename and move, and trash restore.
PostgreSQL enforces the rule with a trigger on each table that locks the parent
folder row, so two writers claiming one name serialize and the loser gets
`409`. Publication selects the name under the project quota lock and then the
folder lock, always in that order. A name shown at creation
is a plan, not a reservation. Another upload can finish first. Publication
rechecks it and returns the actual name.

`Upload-Filename` contains the UTF-8 filename encoded as Base64. Creation
returns the planned name. Completion and the completion receipt return the
actual name. `Upload-Conflict` carries the stable conflict code, including on
`HEAD`, whose response has no body. Ordinary conflict responses also include
the code in their JSON body.

Anonymous drops continue to reject conflicts with `409 filename_conflict`.
They do not accept a TUS conflict policy or replace existing content. Skip and
keep-both controls are available on the authenticated project upload path.
The `replace` policy requires upload and delete permissions, a target file ID,
and its expected current revision ID. It retains version history and rejects
stale replacements. See [Version history](versions.md) for metadata and limits.

### Orphan cleanup

A session that dies without publishing must not leave debris, and debris must
not be mistaken for a file:

- Deleting a session queues its staging objects in the durable object-deletion
  queue. This also covers cancellation, expiry, and cascading project deletion.
- A block registered before a crash is still tracked even if its write did not
  finish or its offset was never committed.
- Staging cleanup excludes a final object referenced by the published file.

---

## Checksums

FileMonk hashes every upload with SHA-256 as it arrives and verifies it again
during assembly:

- FileMonk persists the hash state itself with each chunk (`checksum_state`),
  so a resumed session continues hashing from where it stopped. The invariant
  is that the stored state describes exactly `offset_bytes` worth of bytes, no
  more, no less.
- FileMonk writes the final digest on the file row and exposes it as a
  `Digest` header on WebDAV reads. The reconciler verifies it later by
  re-hashing a sample of stored objects against it.

Rewriting a short tail hashes only the newly received bytes. FileMonk does not
count previously acknowledged bytes twice. Publication verifies the assembled
bytes before it creates the file record.

---

## Quotas and limits

Two checks, on purpose:

1. **At creation**: the project's storage quota against used-plus-declared
   bytes (`507`), and the per-project file size ceiling (`413`).
2. **At publish**: the insert goes through a quota chokepoint that re-reads
   the project's usage under its row lock and charges the new bytes atomically
   (`507` again if full).

The first check is advisory. It stops an upload that obviously cannot fit.
The second is the quota. Two sessions that both read the same "room available"
conclusion can still both be wrong. Only the locked insert decides.

File-size ceilings resolve per project: project override, else the owning
team, else the instance setting. A team's number wins even when it is
higher than the instance's. An administrator who set it meant it.

---

## Anonymous drops (the third door)

A public upload link (`AllowUpload` on a folder share) accepts a single
`multipart/form-data` `POST` with a `file` field, no TUS, no session, no
account. This is a deliberate trade. Resumability needs server-side session
state keyed by an id, and handing that to unauthenticated callers would let
anyone hold storage and rows open. A drop is one request that either lands
whole or leaves nothing behind.

What still applies:

- **Quota** (`507`) and **duplicate names** (`409`), re-checked under the lock
  at publish.
- **A hard 2 GiB per-file cap** even when the instance sets no limit at all,
  since "unlimited" is not a reasonable thing to extend to anonymous callers.
- **Rate limiting**: 30 drops per 10 minutes per link token *and* per client
  address, because a public link is a standing invitation and the size cap
  says nothing about aggregate volume.
- **Attribution**: whoever created the link owns the file. The audit
  entry records the anonymous actor and the token prefix.
- **Write-only**: a drop link never lists or serves the folder, so people who
  submit cannot read what others submitted.

Large anonymous uploads that need resumability should go through a real
account, which is the answer the design is nudging toward anyway.
