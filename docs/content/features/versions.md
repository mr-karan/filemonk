---
title: File version history
---

# File version history

FileMonk keeps a stable file ID while its contents change. Each version uses a
separate immutable storage object. This works with local storage, AWS S3,
MinIO, and R2. S3 bucket versioning is not required.

Open a file's action menu and select **Version history** to see its retained
versions, uploader, creation time, size, and SHA-256 checksum. Project readers
can list history. Download permission allows downloading an older version.
Resource grants and public links do not grant access to version history.

## Replace and restore

**Upload a new version** keeps the file's name, location, metadata, expiry,
and share links. The selected local file may have a different name. The project
upload queue also offers **Replace existing (keep history)** for files visible
in the current folder. Both actions require upload and delete permissions.

Replacement uploads use TUS staging and retain acknowledged progress. After a
reload, reselect the original local file to resume, or use the upload recovery
queue in the containing folder. A replacement targets a specific file ID and
expected revision ID. If another writer publishes first, the stale upload
returns `409 revision_conflict`. Cancel that upload and reload before deciding
whether to replace the newer version.

**Restore** copies the selected version to a fresh object and publishes it as a
new current version. It does not rewind the version number or remove newer
history, except when the retention limit requires pruning. S3 performs the copy
server-side, using multipart copy for large objects. A restore request has a
ten-minute deadline. A failed copy or quota check leaves the current version
intact. Uncommitted objects remain tracked for cleanup. A WebDAV overwrite that
streams for longer than the two-hour object grace keeps extending its cleanup
deadline while bytes arrive, so a slow write is not reaped before it publishes.

Existing public share links follow the current version after replacement or
restore. They cannot list or select historical versions. A presigned download
URL already issued for an older version can remain valid for up to two minutes.

## Retention and quota

Administrators configure **Versions per file** under **Settings → Files**.
The `file_version_limit` instance setting defaults to **10**, including the
current version. The supported range is 1 through 100.

Every successful replacement or restore applies the current limit. With a limit
of 10, version 11 removes the oldest retained version. Lowering the setting
takes effect on each file's next replacement or restore. It does not immediately
delete history across the instance. Version numbers remain monotonic after pruning.

All retained versions of live files count toward project quota. File listings
show the current size. Project storage usage includes history. Publication
checks quota after applying retention, within the same transaction. A quota
failure rolls back both publication and pruning.

Trash retains the file and its history under the existing trash policy. As with
other trashed content, the live-file quota excludes these bytes.
Restoring from trash charges the retained versions back to quota. Expired or
trashed files do not expose their history through download routes.

Pruning and final purge record object deletions in the durable deletion outbox.
The existing two-hour grace period covers database-dump/object-copy backups.
File, folder, and project purges include history. Retained historical objects
also participate in missing-object and checksum reconciliation.

These are full objects, not deltas. Ten 100 MB versions use roughly 1 GB before
temporary staging, trash, and deletion grace. Native S3 bucket versioning may
retain additional noncurrent objects after FileMonk deletes a key. Manage those
with a separate bucket lifecycle policy.

## API

| Method | Path under `/api/v1/projects/{slug}` | Permission |
|--------|------------------------------------|------------|
| GET | `/files/{id}/revisions` | File read |
| GET | `/files/{id}/revisions/{revisionID}/download` | File download |
| POST | `/files/{id}/revisions/{revisionID}/restore` | File upload and delete |

Restore accepts `{"expected_revision_id":"<current revision UUID>"}`.
It returns the updated file, including its new `revision_id` and
`revision_number`. A stale expectation returns 409, and insufficient quota
returns 507. All routes require project access and scope the selected revision
to both the project and logical file.

To upload a replacement, create a normal TUS session with metadata:

- `conflict_policy`: `replace`
- `replace_file_id`: logical file UUID
- `expected_revision_id`: current revision UUID
- `filename` and `folder_id`: the target's current name and folder

Each metadata value uses normal TUS Base64 encoding. Completion and recovered
completion receipts return the logical file ID in `X-File-Id`, which differs
from the upload session ID for a replacement. File expiry and metadata remain
on the logical file. Replacement upload TTL fields do not reset them.

WebDAV `PUT`, and file-over-file `COPY` and `MOVE`, retain the destination's
identity and history. `MOVE` puts the source identity in trash after copying its
current bytes into a new destination version, in the same quota transaction.
Stale concurrent writes return 412. `PUT` also accepts an `If-Match` ETag.

Creation and purge audit events use `file.revision.create` and
`file.revision.purge`. Historical downloads and restores use
`file.revision.download` and `file.revision.restore`. Events include the stable
file ID and revision ID.

## Existing files and backups

Migration assigns existing files their first revision ID without moving or
copying any objects. Files with no recorded checksum display **Not recorded**.
Older WebDAV superseded entries already in trash remain recoverable there.
FileMonk does not guess their parent file from a filename.

Back up the database and all storage objects together, as described in
[Backups](../operations/backups.md). A database-only backup cannot recover
historical file bytes. The down migration refuses to run while retained
revisions or replacement sessions exist.
