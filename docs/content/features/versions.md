---
title: Version history
description: >-
  See, download, and restore earlier versions of a FileMonk file, set how many
  versions to keep, and replace a file through the API.
---

# Version history

When you replace a file, FileMonk keeps the earlier content as a version. The file
keeps its name, place, share links, and expiry.

![Version history for campaign-brief.md, with three versions, the person who uploaded each, the size, the checksum, and buttons to upload, download, or restore](../screenshots/16-version-history.png){ width="1760" height="657" }

Select **Version history** in the menu of a file. Everyone who can see the project
can open the list. People who only have a link or access to a shared folder cannot.

## Replace a file

Select **Upload new version** on the version page. The file you choose can have a
different name. You can also upload a file with the same name into the folder and
choose **Replace**. Saving a file over WebDAV adds a version too.

Replacing a file needs permission to upload and to delete. If someone else replaced
the file while you were uploading, FileMonk refuses yours with `revision_conflict`.
Reload the page, look at the new version, and decide whether to replace it.

## Restore a version

Select **Restore** beside a version. FileMonk copies it to a new version at the top
of the list, so the versions in between stay. Share links serve the restored
content from then on.

## How many versions are kept

FileMonk keeps ten versions of each file, including the current one. Change this
under **Administration > Settings > Files**, in **Versions per file**, to a number
between 1 and 100.

A new version removes the oldest one over the limit. If you lower the limit,
existing versions stay until the next time each file is replaced or restored.

Every version is a full copy. Ten versions of a 100 MB file use 1 GB, and they all
count toward [storage limits](storage.md#limit-precedence). A file in the trash
keeps its versions, but the trash does not count.

If versioning is on in your S3 bucket, the bucket keeps its own copies after
FileMonk deletes them. FileMonk does not need bucket versioning. Use a lifecycle
rule on the bucket to remove those copies.

## Replace a file through the API

| Method | Path under `/api/v1/projects/{slug}` | Permission |
|---|---|---|
| `GET` | `/files/{id}/revisions` | Read files |
| `GET` | `/files/{id}/revisions/{revisionID}/download` | Download files |
| `POST` | `/files/{id}/revisions/{revisionID}/restore` | Upload and delete files |

To restore, send `{"expected_revision_id": "<current revision UUID>"}`. The
response is the file with its new `revision_id` and `revision_number`. The server
answers `409` if the current version has changed, and `507` if there is no space.

To replace a file in one request, send `conflict_policy=replace` with a
[single-request upload](../api/overview.md#single-request-upload). The same content
again does not add a version.

To replace a large file, create a [resumable upload](../api/resumable-uploads.md) with this
metadata:

- `conflict_policy`: `replace`
- `filename` and `folder_path`: the name and folder of the file
- `expected_revision_id`, optional: the UUID of the version you expect. The upload gets a
  `409` if the file has a newer one

When it finishes, `X-File-Id` holds the UUID of the file and not of the upload.
A replacement keeps the file's expiry date. If the project has a maximum lifetime,
a replacement can only bring that date closer, and a `ttl_days` over the maximum
gets a `400`.

The audit log records `file.revision.create`, `file.revision.download`,
`file.revision.restore`, and `file.revision.purge`.
