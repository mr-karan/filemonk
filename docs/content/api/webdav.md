---
title: WebDAV
description: >-
  Mount a FileMonk project over WebDAV at /dav/{slug}/, with client setup,
  supported methods, and conditional writes.
---

# WebDAV

Each project has its own WebDAV URL. Replace `marketing` with the project slug.

```text
https://files.example.com/dav/marketing/
```

Use HTTPS. Every request, including `OPTIONS`, uses HTTP Basic authentication.
Enter your email as the username and a personal access token as the password.
For a service account, use its generated email address and a token issued to
that account.

Create a token under **Account > Access tokens**. Choose **Read and write** to
save files. A read-only token allows `OPTIONS`, `GET`, `HEAD`, and `PROPFIND`.
A project-scoped token works only for its project. An expired or revoked token
gets the same `401 Unauthorized` as an invalid token. The response does not
say why.

## Clients

Use any WebDAV client with your project's URL, your email address, and a token.

| Client | Use it to |
|---|---|
| rclone | Copy, sync, and move files, or mount a project as a writable folder. |
| GNOME Files and other GVfs apps | Create folders, and upload, open, rename, and delete files. |
| cadaver and curl | Work from a terminal or a script. |
| macOS Finder | Browse and download. To upload from a Mac, use the browser or rclone. |
| Windows Explorer | Map a project as a network drive over HTTPS. Windows stops at 50 MB for each file unless you [raise its limit](https://learn.microsoft.com/en-us/iis/publish/using-webdav/using-the-webdav-redirector#webdav-redirector-registry-settings). |

### rclone

Run `rclone config` and create a WebDAV remote. Choose `other` for the vendor.
Enter the token at the password prompt. The saved configuration looks like this.

```ini
[marketing]
type = webdav
url = https://files.example.com/dav/marketing/
vendor = other
user = you@example.com
pass = <obscured token>
```

Add `--ignore-times` when files can change without changing size. rclone
[compares WebDAV files by size only](https://rclone.org/webdav/#modification-times-and-hashes),
so by default it treats an edit from `one` to `two` as already copied.

Use [`--ignore-times`](https://rclone.org/docs/#i-ignore-times) to transfer
every source file. This also uploads unchanged files. Each replacement
creates a version, consumes storage while retained, and can push older
versions past the retention limit.

```sh
rclone copy --ignore-times reports marketing:reports
rclone check --download reports marketing:reports
```

[`check --download`](https://rclone.org/commands/rclone_check/) reads the
contents of both sides. It costs a download of the remote files it compares.
It reports differences without repairing them.

Use `sync` only when the source should replace the destination. It deletes
destination files missing from the source. Preview the changes first.

```sh
rclone sync --ignore-times --dry-run reports marketing:reports
rclone sync --ignore-times reports marketing:reports
rclone check --download reports marketing:reports
```

For a writable mount, use `rclone mount marketing: mountpoint --vfs-cache-mode writes`.
The cache lets rclone determine the file size before upload.

## Saving without overwriting another edit

Keep the strong `ETag` from the file you read. Send it with `If-Match` when
you save. FileMonk uses the immutable revision ID, so even two same-size
writes in the same second have different tags. `Last-Modified` has only
one-second precision.

```sh
url=https://files.example.com/dav/marketing/report.txt
curl -u you@example.com -i "$url"
# After editing, substitute the quoted ETag from that GET.
curl -u you@example.com -i -T report.txt -H 'If-Match: "revision-id"' "$url"
```

On `412 Precondition Failed`, keep your local edit. Read the current file and
reconcile the changes before retrying. A save without a validator can replace
an edit that was already on the server when the save started.

| Condition | Effect |
|---|---|
| `If-Match: *` | A PUT may replace an existing file but cannot create one. |
| `If-None-Match: *` | A PUT may create a file but cannot replace one. |
| `If-Match` with a list | At least one strong tag must match. Takes precedence over `If-Unmodified-Since`. |
| `If-None-Match` with a list | A weak or strong match returns `304` for GET or HEAD and `412` for writes. Takes precedence over `If-Modified-Since`. |
| DAV `If` | Accepts untagged and resource-tagged lists. Conditions in a list must all hold. Any matching list suffices. FileMonk issues no state tokens, so a positive state-token test fails. |

A write with a condition also needs permission to read the target, or its folder
when the target does not exist. Otherwise FileMonk answers `403`. The exception
is `If-None-Match: *` on a new file, which needs only permission to upload.

For MOVE and COPY, HTTP preconditions apply to the source. Use `Overwrite: F`
to protect an occupied destination, or a tagged DAV `If` list to check a
destination ETag. For example, replace the placeholder with the destination's
quoted tag in `If: <https://files.example.com/dav/marketing/report.txt> (["revision-id"])`.

When publishing a replacement, FileMonk checks the destination revision,
name, parent folder, and parent path again under the project lock. If someone
moves the target during the upload, the upload cannot follow it to the new
path.

## Methods and permissions

The token owner needs `project.read` to access the project. FileMonk checks
the caller's project permissions and applicable share grants for operations
on files and folders.

| Method | Behavior and permissions |
|---|---|
| `OPTIONS` | Returns the DAV level and allowed methods. |
| `GET` | Downloads a file with `file.download`. A folder returns a short HTML page with its path and requires `folder.read`. |
| `HEAD` | Returns the headers of a full GET without a body. Requires `file.read` or `folder.read`. |
| `PROPFIND` | Reads properties with `file.read` or `folder.read`. |
| `PROPPATCH` | Properties are read-only. A valid request with a write-enabled token and read access returns `207` with `403` for each property. |
| `PUT` | Creates a file with `file.upload`. Replacement also requires `file.delete`. |
| `MKCOL` | Creates a folder with `folder.create`. Returns `201`, `405` for an occupied path, or `415` for a nonempty body. |
| `MOVE` | Requires the file or folder's rename permission when the name changes and move permission when the parent changes. |
| `COPY` | Requires `file.read` on the source and `file.upload` at the destination. Folder COPY returns `400` at every depth. |
| `DELETE` | Moves the entry to the trash with `file.delete` or `folder.delete`. Returns `204`. |
| `LOCK`, `UNLOCK` | Return `501 Not Implemented` with a write-enabled token. |

File GET supports `Range` and `If-Range`. A successful partial read returns
`206`. The server sends files as attachments. For the stored SHA-256 checksum,
request the `urn:filemonk` property `sha256` with PROPFIND.

### Writes and version history

PUT requires `Content-Length`. An unknown length returns `411`. A file path
ending in a slash returns `400`. New names must be valid UTF-8 and contain
only characters XML 1.0 can represent. Use the [TUS API](../features/uploads.md)
for resumable uploads.

PUT, COPY, and MOVE return `201` for a new destination and `204` for a
replacement. The parent folder must exist or the request returns `409`.
File size and storage limits can reject uploads with `413` and `507`,
respectively. The upload extension policy applies to PUT, COPY, and file
renames.

MOVE and COPY require a `Destination` in the same project. Use an absolute
path or an absolute URL on the request origin or its configured base origin.
A different origin returns `502`. A different project returns `400`. Moving
or deleting the project root returns `403`.

Replacing an entry requires delete permission on that entry. File-over-file
PUT, COPY, and MOVE preserve the destination file ID and create a new version.
MOVE over a file also requires delete permission on the source file and upload
permission on the destination file. When a replacement involves a folder,
the old destination goes to the trash. Retained versions count toward quota.
See [file version history](../features/versions.md) for recovery and pruning.

### Properties and depth

Use `Depth: 0` for the requested resource or `Depth: 1` to include its
immediate children. Folder hrefs end with a slash. Omitting Depth requests
infinity. FileMonk returns `403` with the DAV `propfind-finite-depth` error
for infinity and `400` for invalid depths.

```sh
curl -u you@example.com -X PROPFIND -H 'Depth: 1' \
	-H 'Content-Type: application/xml' \
	-d '<propfind xmlns="DAV:"><prop><getetag/><getcontentlength/></prop></propfind>' \
	https://files.example.com/dav/marketing/
```

A successful PROPFIND returns `207 Multi-Status`. An empty body or `allprop`
requests all available properties. `propname` returns names without values.
A `prop` request returns the selected properties and a separate `404 propstat`
for unavailable names. Malformed XML returns `400`. PROPFIND and PROPPATCH
bodies over 64 KiB return `413`.

Files and folders expose `displayname`, `resourcetype`, `getetag`,
`getlastmodified`, `creationdate`, and `getcontenttype` in the `DAV:` namespace.
Folders have weak ETags. Files also expose `DAV:getcontentlength` and two
properties in `urn:filemonk`. The `resource-id` property holds the stable file
ID. The `sha256` property holds the hexadecimal checksum when available.
