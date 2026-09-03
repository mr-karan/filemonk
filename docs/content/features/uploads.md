---
title: Uploads
---

# Uploads

How bytes get into FileMonk, and what the server promises while they are in
flight.

There are three doors. The browser and the REST API use a resumable TUS
session, which is what this page is about. A mounted drive uses WebDAV `PUT`,
covered in [WebDAV](../api/webdav.md). A public drop link accepts one
`multipart/form-data` request from someone with no account at all. The last
section covers how that differs.

The common thread: an upload is a distributed transaction between a client, a
Postgres row, and an object store. Every rule below exists because some part of
that trio can fail after the others have committed.

An administrator can also restrict new filenames to an extension allowlist in
Administration → Settings → Files. The empty default is unrestricted. An active
list is matched case-insensitively against complete suffixes, not MIME type or
file contents, and applies to TUS creation plus every later chunk. If the policy
changes while a session is paused, its next `PATCH` is rejected with `415`
without advancing the offset.

---

## The protocol

FileMonk speaks TUS 1.0.0 (the `creation` and `termination` extensions) under
`/api/v1/projects/{slug}/upload/`. The route requires the `upload` permission,
so viewers cannot start a session.

| Request | Purpose |
|---|---|
| `POST /upload/` | Create a session. Sends `Upload-Length` and `Upload-Metadata`. |
| `HEAD /upload/{id}` | Recover the current offset after an interruption. |
| `PATCH /upload/{id}` | Send one chunk at the offset the server last reported. |
| `DELETE /upload/{id}` | Cancel and discard everything the session holds. |

Every request and response carries `Tus-Resumable: 1.0.0`; anything else is a
`412 Precondition Failed`. When an instance-wide maximum file size is set, the
server also advertises it as `Tus-Max-Size`.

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

The final `PATCH` returns the created file's id in an `X-File-Id` header.

---

## Creating a session

`Upload-Metadata` is a comma-separated list of `key base64(value)` pairs. The
keys FileMonk reads:

| Key | Meaning |
|---|---|
| `filename` | Required. Any path components are stripped to the basename; a name that is empty or only traversal after that is a `400`. |
| `folder_id` | Target folder UUID. Omitted means the project's root folder. A folder from another project is a `400`. |
| `content_type` | MIME type. The conventional TUS key `filetype` is accepted as a fallback; anything else lands as `application/octet-stream`. |
| `ttl_days` | Per-upload expiry, a positive number. |
| `clear_ttl` | `true` means keep this file indefinitely, overriding any folder or project default. |

Three limits are checked before the session exists:

- **File size** (`413`): resolved per project. A team's ceiling overrides the
  instance setting in either direction, so a project can allow more or less
  than the instance default.
- **Storage quota** (`507`): used bytes plus the declared length against the
  project's quota. A quota that cannot be *read* is a `500`, not a pass:
  admitting the upload on a database hiccup would turn the hiccup into an
  unenforced quota.
- **Multipart part count** (`413`): on S3-compatible storage the session is a
  native multipart upload, with a part size of at least 5 MiB (the larger of
  the configured chunk size and S3's minimum). More than 10,000 parts is
  refused outright.
- **File extension policy** (`415`): when enabled, the filename must end in a
  configured extension. The response code is `file_type_not_allowed`; an empty
  extension list disables this check exactly as older installations expect.

On the local-filesystem backend there is no multipart; chunks assemble into a
scratch file on the server's disk (see [Interruption and
resume](#interruption-and-resume)).

### Empty files

An `Upload-Length: 0` is published at creation time: the file row, the empty
object, the checksum of nothing. There is no session to resume and nothing to
send. A client that sees offset 0 equal to length 0 is already done. This is
deliberate; marker files and untouched documents are ordinary files, and every
other path in the system handles them.

---

## Sending chunks

A `PATCH` must carry `Upload-Offset` exactly equal to the session's current
offset, `Content-Type: application/offset+octet-stream`, and a `Content-Length`
(the body is not read as a stream of unknown length). Violations:

| Condition | Status |
|---|---|
| Offset does not match the session | `409`, recover with `HEAD` |
| Wrong content type | `415` |
| Missing `Content-Length` | `400` |
| Chunk larger than the configured chunk size (or the multipart part size) | `413` |
| Chunk would pass the end of the file | `400` |

Multipart sessions add two rules: the offset must be part-aligned, and every
chunk except the last must be a full part. In practice that means "send
part-sized chunks and a short tail", which is what TUS clients configured with
the server's chunk size do anyway.

Success is `204 No Content` with the new `Upload-Offset`.

---

## One writer at a time

Two mechanisms guard a session, and they answer different questions.

**The lease** answers "who is allowed to write right now". Each `PATCH` takes
a lease on the session, held for the duration of the chunk and expiring after
5 minutes. A second `PATCH` while one is in flight gets `409 another request
is writing to this upload`; busy is worth retrying. A session that no longer
exists reports `404`, which is not.

**The offset compare-and-swap** answers "may this request commit its result".
Bytes reach storage *before* the offset is written, so a lease can expire
mid-chunk and another request can take over while the first is still running.
When the first finally tries to record its progress, the swap from its stale
offset fails and the client sees `409 upload offset changed; re-read it with
HEAD and resume`. The takeover's result stands; the loser's does not.

For a client this collapses to one rule: **any `409` means `HEAD` first, then
decide**. The `HEAD` tells you whether to resume from a new offset, restart
from zero, or give up because the session is gone.

---

## Interruption and resume

Resumption is server-side state, not client heroics:

- The offset lives in Postgres (`incomplete_uploads`).
- On multipart backends, each chunk is a stored part with its ETag recorded.
- On the local backend, chunks append to a scratch file at
  `$TMPDIR/filemonk_uploads/{upload-id}`.

A resumed client `HEAD`s the offset and continues from there. Two things can
make that impossible:

**The scratch file no longer matches the offset.** The database and the disk
have different lifetimes: a container redeploy mid-upload, a reboot with
`/tmp` on tmpfs, a tmp-reaper aging out a paused upload, or a second replica
taking the next chunk all leave Postgres claiming progress the disk cannot
account for. The server detects a scratch file *shorter* than the recorded
offset, rewinds the session to zero, and answers the next `PATCH` with `409
upload must restart: the partial upload is no longer on the server`. The
client re-sends from the beginning. Silently continuing instead would publish
a file of exactly the right length with zeros where the prefix was, which is
why the check exists. A scratch file *longer* than the offset is fine; that is
what a failed finalization leaves, and the retry overwrites from the offset.

!!! warning
    Local-backend uploads are pinned to the machine holding the scratch file.
    Behind a load balancer, route one upload session to one replica, or expect
    the rewind-and-restart path to fire whenever a chunk lands elsewhere.

**The session expired.** Sessions live 24 hours without progress. `HEAD` and
`PATCH` check inline and return `404 upload expired` (after cleaning up); a
background sweep, triggered at most every five minutes from session creations,
removes the rest.

---

## Finalization

The last chunk is where the two-phase nature shows. This is the ordering, and
the reason for it:

```mermaid
stateDiagram-v2
    [*] --> uploading: POST creates session
    uploading --> uploading: chunk lands (offset CAS)
    uploading --> finalizing: final chunk — BeginFinalizing
    finalizing --> published: object complete + file row written
    finalizing --> finalizing: retry re-sends the final chunk
    published --> [*]: session deleted
```

When the final chunk's bytes are safely stored, the session moves to
`finalizing`, but **the offset stays where the last chunk started**. It only
reaches the full size when the object is complete *and* the file row exists.
If the offset were advanced first, a failure below would strand the session at
a terminal offset: the client would have nothing left to send and no way to
recover.

What a retry looks like from there:

- **The client re-`HEAD`s, re-sends the final chunk.** For local-backend
  sessions the scratch file is intact; the chunk is re-written from the offset
  and the object re-`Put`.
- **Multipart is different, and harder.** Completing a multipart upload spends
  its upload id; nothing can be added to it afterwards. A session in
  `finalizing` whose object already exists takes a special path: the resent
  chunk is read purely to finish the checksum, its bytes discarded, and the
  file row is written from the object that is already in the bucket. Without
  this, an upload one database write from finished could never be finished at
  all.
- **A crash after the row was published** leaves a live file and a stale
  session pointing at it. The retry collides with its own earlier success; the
  handler recognizes that, deletes the session, and returns success with the
  existing file's id. Finalization is idempotent by construction: the file
  row carries the upload's own id.

### Duplicate names

Publishing a file into a folder that already holds that name is a `409 a file
with that name already exists`, not a `500`, because it is the one thing the
caller can act on. The session is kept so the conflict can be cleared (delete
or rename the other file) and the final chunk re-sent, rather than paying for
the whole upload again.

### Orphan cleanup

A session that dies without publishing must not leave debris, and debris must
not be mistaken for a file:

- `DELETE` (termination) discards the session, aborts any multipart upload,
  and removes the scratch file.
- A `finalizing` session that expires without a file row has a complete object
  nothing references. Expiry deletes that object too, because the multipart
  id is spent and aborting it no longer does anything.
- A `finalizing` session whose file row *did* land (the crash window above) is
  a live file, not debris. Cleanup checks before deleting.

---

## Checksums

Every upload is SHA-256 hashed as it streams, without a second pass over the
bytes:

- The hash state itself is persisted with each chunk (`checksum_state`), so a
  resumed session continues hashing from where it stopped. The invariant is
  that the stored state describes exactly `offset_bytes` worth of bytes, no
  more, no less.
- The final digest is written on the file row, exposed as a `Digest` header on
  WebDAV reads, and verified later by the reconciler, which re-hashes a sample
  of stored objects against it.

The invariant is why a failed finalization's retry re-sends the final chunk
rather than "just finishing": the persisted state deliberately stops before
it, and the resent bytes are what completes the hash. Hashing the final chunk
twice (once before the failure was known, once on retry) would record a digest
that condemns an intact file.

---

## Quotas and limits

Two checks, on purpose:

1. **At creation**: the project's storage quota against used-plus-declared
   bytes (`507`), and the per-project file size ceiling (`413`).
2. **At publish**: the insert goes through a quota chokepoint that re-reads
   the project's usage under its row lock and charges the new bytes atomically
   (`507` again if full).

The first check is advisory: it stops an upload that obviously cannot fit.
The second is the quota. Two sessions that both read the same "room available"
conclusion can still both be wrong; only the locked insert decides.

File-size ceilings resolve per project: project override, else the owning
team, else the instance setting. A team's number wins even when it is
higher than the instance's. An administrator who set it meant it.

---

## Anonymous drops (the third door)

A public upload link (`AllowUpload` on a folder share) accepts a single
`multipart/form-data` `POST` with a `file` field, no TUS, no session, no
account. This is a deliberate trade: resumability needs server-side session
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
- **Attribution**: the file is owned by whoever created the link; the audit
  entry records the anonymous actor and the token prefix.
- **Write-only**: a drop link never lists or serves the folder, so people who
  submit cannot read what others submitted.

Large anonymous uploads that need resumability should go through a real
account, which is the answer the design is nudging toward anyway.
