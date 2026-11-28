---
title: WebDAV
---

# WebDAV

Mount a project as a drive: Finder, Windows Explorer, GNOME Files, rclone,
Cyberduck, anything that speaks class-1 WebDAV.

FileMonk implements DAV class 1: `OPTIONS`, `HEAD`, `GET`, `PROPFIND`, `PUT`,
`DELETE`, `MKCOL`, `MOVE`, `COPY`, under a dedicated namespace, one mount per
project. `LOCK`/`UNLOCK` return `501 Not Implemented`, which matters for some
clients (see [Quirks](#quirks)).

The endpoint reuses the same repositories, storage backends, RBAC, trash and
audit trail as the web UI and the REST API. A file that arrives over a mounted
drive is not a second-class citizen: it gets the retention policy, the quota,
the checksum, and the recoverable delete.

---

## Base URL and authentication

```text
https://files.example.com/dav/{project-slug}/
```

Every request, `OPTIONS` included, authenticates with HTTP Basic:

- Username: your account email.
- Password: a personal access token, created under your user settings. PATs
  carry the `fm_pat_` prefix. The password is not your login password, because
  a mount hands credentials to every process that can read it, and a PAT can
  be revoked without touching the account.

The username must match the token's owner. A bad or missing token gets `401`
with `WWW-Authenticate: Basic realm="FileMonk WebDAV"`. A revoked or expired
token says so in the response body. Use HTTPS, since Basic auth sends the
token on every request.

After auth, `LoadProject` resolves the project from the slug and requires
`project.read` (instance admins bypass project checks). Non-members get `403`.
Once inside the project, resource operations evaluate the union of the caller's
project permissions and any share grants on the target path.

---

## Methods

| Method | Purpose | Permission |
|---|---|---|
| `OPTIONS` | Capabilities (`DAV: 1`, `Allow`) | `project.read` |
| `HEAD`, `GET` | Read files, folder metadata | `file.read` / `file.download` / `folder.read` |
| `PROPFIND` | List a folder or stat a resource | `folder.read` / `file.read` |
| `PUT` | Upload or overwrite a file | `file.upload` (plus `file.delete` on overwrite) |
| `MKCOL` | Create a folder | `folder.create` |
| `MOVE` | Rename or move within the project | `file.rename`/`folder.rename` when renaming, `file.move`/`folder.move` when moving |
| `COPY` | Copy a file within the project | `file.read` on source, `file.upload` on destination |
| `DELETE` | Trash a file or folder | `file.delete` / `folder.delete` |
| `LOCK`, `UNLOCK` | Not implemented | `501` |

Overwriting an existing destination (`PUT` over a file, `MOVE`/`COPY` onto an
occupied name) also requires delete permission on the replaced resource
(`file.delete` or `folder.delete`). Replacing content is a destruction,
whatever the method is called. The `uploader` role exists to fill
a drop-box folder without being able to empty it, so it can `PUT` new files
but not overwrite, delete, or move existing ones. `viewer` is read-only.

---

## PROPFIND

`Depth: 0` returns the resource itself. `Depth: 1` adds its children. Anything
else is refused:

```bash
curl -u 'you@example.com:fm_pat_…' \
  -X PROPFIND -H 'Depth: 1' \
  https://files.example.com/dav/marketing/
```

```xml
<?xml version="1.0" encoding="UTF-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/marketing/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>/</D:displayname>
        <D:resourcetype><D:collection/></D:resourcetype>
        <D:getetag>W/"0b2f…:1720000000"</D:getetag>
        <D:getlastmodified>Mon, 02 Jun 2025 09:14:03 GMT</D:getlastmodified>
        <D:creationdate>2025-06-01T08:00:00Z</D:creationdate>
        <D:getcontenttype>httpd/unix-directory</D:getcontenttype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/marketing/report.txt</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>report.txt</D:displayname>
        <D:resourcetype></D:resourcetype>
        <D:getcontentlength>1024</D:getcontentlength>
        <D:getcontenttype>text/plain; charset=utf-8</D:getcontenttype>
        <D:getetag>"1c9d…:1720000000:1024"</D:getetag>
        <D:getlastmodified>Mon, 02 Jun 2025 09:14:03 GMT</D:getlastmodified>
        <D:creationdate>2025-06-01T08:00:00Z</D:creationdate>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
    <D:propstat>
      <D:prop>
        <FM:resource-id>1c9d…</FM:resource-id>
        <FM:sha256>9f2b…</FM:sha256>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>
```

The response is always the full live-property set. The request body does not
filter per-property. Beyond the standard properties, files carry
`FM:resource-id` (the file's UUID) and `FM:sha256` (its upload digest).

ETags: files get strong etags of the form
`"{file-id}:{updated-at-unix}:{size}"`. Folders get weak ones,
`W/"{folder-id}:{updated-at-unix}"`. Collections always have trailing-slash
hrefs.

---

## GET and HEAD

A file `GET` streams from the project's storage backend with full conditional
and range support, using `Range`, `If-Range`, `If-None-Match`,
`If-Modified-Since`, and `206 Partial Content`, via Go's `http.ServeContent`,
backed by a ranged reader. The reader fetches bounded 8 MiB windows from
storage rather than the whole object, so serving the first 4 KiB of a 10 GiB
file costs 8 MiB of egress, not 10 GiB. A `HEAD` returns the same headers
without the body.

Response headers on files:

```text
Content-Type:  the stored MIME type (else guessed from the extension,
               else application/octet-stream)
Content-Length, ETag, Last-Modified
Digest: sha-256=<hex>          the checksum recorded at upload
```

!!! note
    Every file `GET` records a `file.download` action with
    `metadata.via = "webdav"` before sending bytes. Clients can issue several
    ranged GETs to open one file. Each request has its own audit entry.

A folder `GET` returns a minimal HTML listing, not an error, because some
browsers and clients probe with plain GET.

---

## PUT

`PUT` creates or replaces a file in one request. It is not resumable. Clients
that need resumability over a mount should use the [TUS API](../features/uploads.md). Two
rules up front: `Content-Length` is required (`411` without it, since a
streamed body of unknown length cannot be quota-checked), and the parent
folder must exist (`409`).

When the administrator enables the upload extension allowlist, `PUT`, `MOVE`
to a new filename, and `COPY` to any filename all check it before writing bytes
or deleting an overwrite target. A rejected file gets WebDAV's normal plain
`415` response. Existing disallowed files can still move without a name change.
Copying one creates a new file and is therefore rejected.

**New file** (`201 Created` + `ETag`):

```bash
curl -u 'you@example.com:fm_pat_…' \
  -T report.pdf \
  https://files.example.com/dav/marketing/report.pdf
```

**Overwrite** (`204 No Content`): saving over an existing name writes the
replacement to a fresh storage key and retains the old object in linked version
history, within the same quota transaction.

### The previous version survives

File-over-file PUT, COPY, and MOVE retain the destination file ID and its
history. The instance keeps 10 versions per file by default, including the
current version. Restoring an older version creates a new current version.
Retained versions count toward quota. Pruning uses the two-hour deletion grace.
See [Version history](../features/versions.md) for settings and recovery.

Limits enforced on this path, same as everywhere:

| Check | Status |
|---|---|
| Per-project max file size (team ceiling overrides instance) | `413` |
| Project quota, including retained versions after pruning | `507` |
| Stale version or failed PUT `If-Match` | `412` |
| Overwrite without `delete` permission | `403` |
| Parent folder missing | `409` |

Files uploaded over WebDAV get the retention policy (folder TTL, else project
default). A mount is not a way around expiry.

---

## DELETE

Deleting a file or folder moves it to the trash (`204`), identical to the same
act in the web UI. A mounted drive is not the one place where deleting is
permanent. Restore works for the retention window, and purging a trash entry
is what finally removes the bytes (through the same delayed object-deletion
queue as everything else).

Deleting the project root is `403`.

---

## MKCOL

Creates a folder (`201 Created`). Bodies are rejected (`415`, per RFC 4918),
a missing parent is `409`, and an existing resource at the path, including the
project root, returns `405`.

---

## MOVE and COPY

Both take a `Destination` header with an absolute URL or an absolute path
within the same project. An absolute URL must match the request origin or the
configured `server.base_url` origin. A different origin returns `502`, and a
different project returns `400`. The destination parent must exist (`409`).
Moving the project root returns `403`, and moving a folder into its own
subtree returns `409`. `Overwrite: F` makes a collision a `412` instead of a
replacement. Overwriting needs delete permission in addition to the method's
own, and `MOVE` checks rename permission when the name changes and move
permission when the parent changes. A file replacing a file keeps the
destination's old content as a version, the same as `PUT` (see
[The previous version survives](#the-previous-version-survives)). An overwrite
that involves a folder on either side sends the replaced resource to the
trash instead.

```bash
curl -u 'you@example.com:fm_pat_…' \
  -X MOVE \
  -H 'Destination: https://files.example.com/dav/marketing/2025/report.pdf' \
  -H 'Overwrite: F' \
  https://files.example.com/dav/marketing/report.pdf
```

`MOVE` renames and relocates metadata only. No bytes move. Folder moves
rewrite the subtree's paths in one transaction. `COPY` duplicates a file
(collections are refused, `400`). The object is copied server-side by the
backend where it can, so nothing streams through the client, and the new row
gets a fresh id, the same checksum, and the retention a new file gets. A copy
does not inherit the source's expiry. Both report `201` when the destination
was free, `204` when it replaced something.

---

## Quirks

Things worth knowing that are not obvious from the spec:

- No `Depth` header is treated as `Depth: infinity`, which is `403`. The
  server supports `0` and `1` only. A client that omits the header entirely is
  refused rather than guessed at. Most clients send it.
- `LOCK`/`UNLOCK` are `501`. Browsing, reading, and whole-file writes work
  everywhere. The gaps are applications that demand a lock lease before
  saving in place (some Office workflows) and Finder's optimistic-move
  behaviour on shared mounts. Where it bites, save as a new file and delete
  the old one, or use rclone.
- The `FM:` property prefix is not namespace-declared in PROPFIND output.
  Lenient clients (rclone, Cyberduck, Finder) ignore unknown properties and
  work fine. Strict XML validators may object. Standard `DAV:` properties are
  properly declared.
- Filenames are XML-escaped in listings by the encoder (`&`, `<`, `>` and
  friends) and percent-encoded in `<D:href>`, so names with `#`, `?`, `%`,
  spaces, or XML characters list and round-trip in Finder and rclone. Folders
  are marked with `<D:collection/>`.
- Audit volume: see the note under GET, one entry per ranged read.
- Metrics exist for this path: `filemonk_webdav_requests_total{method,status}`,
  request duration, bytes in/out, and PROPFIND children returned. Useful for
  spotting a client that is polling a large folder.

---

## Client recipes

### macOS Finder

`⌘K` (Connect to Server):

```text
https://files.example.com/dav/marketing/
```

Name: your email. Password: the PAT (`fm_pat_…`). Read and copy are solid.
See the locking note above for in-place saves.

### Windows

Map a network drive to the same HTTPS URL, credentials identical. The
built-in WebClient service only sends Basic auth over HTTPS by default, which
is another reason the mount URL should be `https://`. For heavy use, rclone is
less temperamental than the redirector.

### rclone

```bash
rclone obscure 'fm_pat_…'     # produces the value for `pass` below
```

```ini
[filemonk-marketing]
type = webdav
url = https://files.example.com/dav/marketing
vendor = other
user = you@example.com
pass = <output of rclone obscure>
```

```bash
rclone lsd filemonk-marketing:
rclone copy ~/report.pdf filemonk-marketing:
rclone moveto filemonk-marketing:draft.txt filemonk-marketing:final.txt
```

`vendor = other` is correct. FileMonk is a generic class-1 server, not
Nextcloud or ownCloud, and those vendor profiles ask for endpoints this
server does not have.

### curl (for scripting)

Everything is plain HTTP. The examples in the sections above
([PROPFIND](#propfind), [PUT](#put), [MOVE and COPY](#move-and-copy)) are
copy-pasteable. `PROPFIND` with `-X` and a manual `Depth` header is the one
curl-ism to remember, since curl has no native DAV verb for it beyond that.

---

## Audit actions

WebDAV operations use the action names below with `metadata.via = "webdav"`.
Rows written before the upgrade keep their original `webdav.*` names.

| Action | Emitted by |
|---|---|
| `file.download` | File GET, before sending bytes |
| `file.upload` | File PUT, including replacement |
| `file.copy` | File COPY, including replacement |
| `file.move` or `folder.move` | File or folder MOVE, including replacement |
| `file.delete` or `folder.delete` | File or folder DELETE |
| `folder.create` | MKCOL |

When PUT, COPY, or MOVE replaces a file with a new revision, its operation
entry includes `metadata.revision_id`. The same replacement writes a
`file.revision.create` entry with the revision ID and number.
