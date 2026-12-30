---
title: Resumable uploads
description: >-
  Upload large files to FileMonk over the TUS 1.0.0 protocol: sessions, chunks,
  resuming after a failure, conflict policies, and status codes.
---

# Resumable uploads

This page is for people who write an upload client. The web interface already
does all of this. See [Uploads](../features/uploads.md) for how to use it.

FileMonk implements [TUS 1.0.0](https://tus.io/protocols/resumable-upload), so an
existing TUS client library works. For a small file, one
[multipart request](overview.md#single-request-upload) is less work.

## Endpoints

All of these are under `/api/v1/projects/{slug}/upload/`. Each one requires the
`file.upload` permission. A read-only token gets `403` from every method.

| Request | Purpose |
|---|---|
| `OPTIONS /` | Report the TUS version, extensions, and largest file size |
| `POST /` | Create a session |
| `HEAD /{id}` | Report how many bytes the server has |
| `PATCH /{id}` | Send bytes, starting at that offset |
| `DELETE /{id}` | Cancel, and discard the bytes |

Send `Tus-Resumable: 1.0.0` with every request except `OPTIONS`. Without it, the
server answers `412`. Only the person who created a session can use it.

## Upload a file

This uploads `launch.mp4` in chunks of 5 MiB:

```bash
BASE=https://files.example.com
FILE=launch.mp4
SIZE=$(wc -c < "$FILE" | tr -d ' ')

# 1. Create the session. Location holds its path.
SESSION=$(curl -fsS -D - -o /dev/null -X POST "$BASE/api/v1/projects/marketing/upload/" \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Tus-Resumable: 1.0.0" \
  -H "Upload-Length: $SIZE" \
  -H "Upload-Metadata: filename $(printf %s "$FILE" | base64 | tr -d '\n')" |
  tr -d '\r' | awk 'tolower($1) == "location:" { print $2 }')

# 2. Send each chunk at the offset that the server reports.
OFFSET=0
while [ "$OFFSET" -lt "$SIZE" ]; do
  OFFSET=$(tail -c "+$((OFFSET + 1))" "$FILE" | head -c 5242880 |
    curl -fsS -D - -o /dev/null -X PATCH "$BASE$SESSION" \
      -H "Authorization: Bearer $FILEMONK_TOKEN" \
      -H "Tus-Resumable: 1.0.0" \
      -H "Upload-Offset: $OFFSET" \
      -H "Content-Type: application/offset+octet-stream" \
      --data-binary @- |
    tr -d '\r' | awk 'tolower($1) == "upload-offset:" { print $2 }')
done

# 3. Read the ID of the finished file.
curl -fsS -I "$BASE$SESSION" \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Tus-Resumable: 1.0.0"
```

If the script stops, send `HEAD` to the session, read `Upload-Offset`, and
continue from there.

## Create a session

Send the file size in `Upload-Length`. Send the rest in `Upload-Metadata`, a list
of `key value` pairs separated by commas, with each value in Base64.

| Key | Meaning |
|---|---|
| `filename` | Required. FileMonk keeps only the last part of a path. |
| `folder_path` | Destination folder, such as `Reports/2026`. Omit it for the top of the project. |
| `create_parents` | `true` creates the folders of `folder_path` that are missing, up to 20. This needs `folder.create`. |
| `folder_id` | UUID of the destination folder, instead of `folder_path` |
| `content_type` | MIME type. `filetype` also works. The default is `application/octet-stream`. |
| `ttl_days` | Lifetime of the file, in days |
| `clear_ttl` | `true` keeps the file with no expiry, unless the instance sets a maximum |
| `conflict_policy` | What to do when the name is taken. See [below](#when-the-name-is-taken). |
| `expected_revision_id` | For `replace`: fail with `409` unless this is the current version |
| `replace_file_id` | For `replace`: the UUID of the file, if you also want to be sure that the name still belongs to it |

The server answers `201` with the session path in `Location`. A file of zero bytes
is finished at this point.

FileMonk looks up `folder_path` once, when you create the session. If someone moves that
folder during the upload, the file goes to it in its new place.

A session expires after 24 hours without new bytes. `Upload-Expires` holds the
time. Checking the offset does not extend it.

## Send bytes

Each `PATCH` needs `Content-Type: application/offset+octet-stream` and an
`Upload-Offset` equal to the server's offset. A chunk can be any size. The server
answers `204` with the new `Upload-Offset` once the bytes are in storage.

One request can write to a session at a time.

## Resume after a failure

After any error or lost connection, send `HEAD` and continue from the
`Upload-Offset` it returns. This holds for every `409` as well. A `404` means the
session expired or was cancelled, so start again.

## Finish

After the last byte, the server assembles the file, checks its SHA-256 checksum,
and adds it to the folder. This continues if you disconnect.

If it finishes within ten seconds, the last `PATCH` returns the file's ID in
`X-File-Id`. Otherwise, send `HEAD` every few seconds until `X-File-Id` appears.
`HEAD` also restarts this step if the server was interrupted. The session keeps
answering `HEAD` for seven days, so a lost response never means a second upload.

## When the name is taken

| `conflict_policy` | Result |
|---|---|
| `error` (default) | `409`, with `Upload-Conflict: filename_conflict` |
| `skip` | `409`, with `Upload-Conflict: upload_skipped` |
| `keep_both` | Stores the file under a free name such as `report (1).pdf` |
| `replace` | Adds a [new version](../features/versions.md#replace-a-file-through-the-api) to the file with that name, or stores a new file if there is none. It also needs the delete permission. |

The server checks the name when you create the session and again when the file is
published, because another upload can take the name in between. `Upload-Filename`
holds the name in Base64. It is the planned name at first and the final name once
the file is published.

A session that hits a conflict at the end keeps its bytes. Clear the conflict and
send `HEAD` to try again, or send `DELETE` to discard it.

## Status codes

| Code | Meaning |
|---|---|
| `400` | Bad metadata, a folder in another project, or fewer bytes than declared |
| `403` | No upload permission, or a read-only token |
| `404` | The session expired, was cancelled, or belongs to someone else. For a new session, the folder of `folder_path` does not exist |
| `409` | Wrong offset, another writer, or a name conflict |
| `412` | `Tus-Resumable` is missing or names another version |
| `413` | The file is larger than the limit, or the chunk passes the end of the file |
| `415` | The file extension is not allowed, or the `Content-Type` of a chunk is wrong |
| `503` | The server has every byte but could not publish the file. Send `HEAD` to try again. |
| `507` | The upload does not fit in a storage limit |
