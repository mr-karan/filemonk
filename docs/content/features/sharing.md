---
title: Sharing
---

# Sharing

FileMonk has two sharing mechanisms, and they answer different questions. A
**public link** is a bearer credential: whoever holds the URL gets what the
link allows, no account required. A **share grant** names a specific user or
group and gives them a role over a file or folder. It is visible in their
"Shared with me" view, attributed in the audit log, and revocable per person.

Everything here is enforced server-side. The dialogs in the UI only decide
what to offer. A direct API call cannot route around any of it. The
Playwright suite pins exactly that: skip-a-password via the API gets a 400,
a disabled feature gets a 403, and a dead link gets a 404 on every public
route.

---

## 1. Link or grant: which one

| | Public link | Share grant |
|---|---|---|
| Recipient | Anyone with the URL | A named user or group, with an account |
| Authentication | None (optional password) | Login required |
| Permissions | Download and browse, nothing more | A role: `viewer`, `uploader`, `editor` |
| Recipient can write | Only via a file-drop link | Yes, per role |
| Revocation | Deactivate the link | Delete the grant |
| Visibility to recipient | The link, wherever you sent it | Listed in their "Shared with me" |

Use a link to *send* something: a client who must not be forced to register,
a one-off delivery, a folder of deliverables. Use a grant to *collaborate*:
an external auditor who needs to work in the tree over weeks, a second team
that should add files but never remove any. A grant is also the only form
that carries a role. No link, drop links included, lets a stranger rename or
delete anything.

Both are created from the share dialog on a file or folder row, or via the
API:

```bash
# Public link (the response carries the token, and the URL is /s/{token})
curl -X POST /api/v1/projects/{slug}/share-links \
  -H "Content-Type: application/json" \
  -d '{"resource_type":"file","resource_id":"…","password":"optional","expires_at":"2026-12-31T00:00:00Z","max_downloads":10}'

# Grant to named people
curl -X POST /api/v1/projects/{slug}/shares \
  -H "Content-Type: application/json" \
  -d '{"resource_type":"folder","resource_id":"…","role":"editor","subjects":[{"type":"user","id":"…"}]}'
```

Both endpoints sit behind the `share.manage` permission: `editor` and
`admin` only. A project viewer can neither create nor revoke either kind.

---

## 2. Public links

![Creating a share link: an optional password, an expiry and a download limit](../screenshots/07-share-link.png)

A link is a row in `share_links` with a token, and the URL is simply

```
https://files.example.com/s/{token}
```

The token is 32 bytes from the cryptographic random generator, encoded as
base64url: 43 characters, no padding. The `/s/` namespace is not enumerable.
The only way to have a token is to be given it.

!!! note
    The token *is* the authorization. Treat a link the way you would treat a
    password: it works for anyone who has it, forever, unless you add one of
    the constraints below. A password on the link is the only thing that
    separates "anyone who has the URL" from "anyone who has the URL *and* one
    more secret".

### Password

Optional at creation, stored as a bcrypt hash. A protected link reveals
nothing until it is unlocked: not the file's name, size, or type. The locked
page shows only that a link exists. The e2e suite asserts the raw page
contains no trace of the filename.

When a browser submits the password to `POST /api/v1/s/{token}/verify`, the
server sets an HMAC-signed `fm_share_unlock` cookie (`HttpOnly`,
`SameSite=Lax`, `Secure` on HTTPS, scoped to `/api/v1/s/{token}`) valid for
15 minutes. Subsequent file and folder ZIP downloads stream straight to disk
through normal browser navigation instead of buffering files in memory.

API clients can send either the unlock cookie or the `X-Share-Password` header:

```bash
curl -H "X-Share-Password: hunter2000" -OJ https://files.example.com/api/v1/s/{token}/download
```

A naked request gets a 401, not the file. Guessing is throttled per token:
**5 failed attempts inside a rolling minute** locks that token out with a
429, on the verify endpoint and the download path alike.

### Expiry

Optional `expires_at`. An expired link returns the same 404 as a nonexistent
one. This is deliberate, so the public endpoints cannot be used to probe
which tokens exist and in what state.

The expiry you request may not be the expiry you get. If the administrator
has set a maximum (`share_max_expiry_days`), the server **clamps** the
request. Asking for a year on a 7-day instance yields a 7-day link. Creating a
link with no expiry at all also yields the maximum. It is never an error. The
response tells you what you actually got. Read `expires_at` from it, not from
what you sent.

### Download limit

Optional `max_downloads`. The counter is incremented conditionally in one
statement, so two simultaneous requests against a one-download link cannot
both succeed. Once exhausted, the link is dead, the same 404 as revoked.

When no limit is set, the count is reporting, not enforcement. If writing the
counter fails, the download still succeeds, and the failure is logged with
the request's trace ID. An operator reading download counts should know they
can undercount, not overcount.

A limit also changes *how* the file is served. See §3.

### Revocation

Revoking deactivates the link (`DELETE /api/v1/projects/{slug}/share-links/{token}`).
The row survives, but every public route and the `/s/{token}` page treat it
as gone. The project's links list shows only active links, so a revoked link
disappears from the dialog rather than lingering as a zombie.

!!! warning
    Any editor can revoke any link in the project, not only links they
    created. The route is gated on the project-level `share.manage`
    permission. There is no per-creator ownership check. For a team tool this
    is intended: the person who needs a link dead is usually not the person
    who made it. Know this before you rely on "my" link.

### One face for every dead link

Unknown token, revoked, expired, exhausted, feature disabled: all return the
same 404 with the same body on the API. The public page renders one
"Link unavailable" screen for all of them. There is no way to tell from the
outside why a link does not work. That also means there is no way to learn
whether a guessed token ever existed.

---

## 3. Folder links: browsing, single files, zip

Sharing a folder shares the tree beneath it. The public page renders a
listing, not a monolithic download, and behind it are three endpoints:

| Route | What it does |
|---|---|
| `GET /api/v1/s/{token}/contents` | Lists the shared folder. `?folder_id=` descends into a subfolder |
| `GET /api/v1/s/{token}/files/{id}/download` | Downloads one file from the listing |
| `GET /api/v1/s/{token}/download` | Streams the whole tree as a zip |

Both the subfolder navigation and the single-file download verify the target
sits **under the shared folder's path, in the same project**. A file ID from
anywhere else, a sibling folder, another project, gets a 403. The link is a
boundary, not a starting point.

The zip is built on the fly and counts as **one** download, charged once the
first file is confirmed readable. An empty folder yields a valid empty zip
and charges nothing. Subdirectory structure is preserved relative to the
shared folder. A ZIP can contain up to 10,000 entries and 10 GiB of
uncompressed file data. The server returns `422` before streaming if the archive
exceeds either limit or takes more than 10 seconds to prepare.

### How bytes are actually served

A share download is either a redirect or a stream, and the choice is a
security decision:

- **Redirect** (HTTP 307 to a presigned object URL) happens only under two
  conditions. The link must have no password and no download limit. The
  backend's presigned URLs must also expire. The URL lives for **2 minutes**.
  A presigned URL is a bearer credential the server cannot withdraw, so this
  window is how long a download can outlive a revocation.
- **Stream** through the server in every other case. A limited link must be
  counted on the path the bytes take. A presigned URL can be replayed without
  passing the server again, which would make `max_downloads` decorative. A
  password-protected link also cannot ask the browser to send the password
  across a cross-origin redirect. Streaming gives correct `Range` handling
  for seekable backends too, so resuming and video scrubbing work.

---

## 4. Instance policy

Four switches in admin settings (`/admin/settings`, or
`PUT /api/v1/admin/settings`) shape every link. Defaults in parentheses.

| Setting | Default | Effect |
|---|---|---|
| `share_links_enabled` | `true` | The kill switch. Off: creating a link returns 403, and **every existing link stops resolving**: page, downloads, contents, verify, uploads. |
| `share_require_password` | `false` | On: a link created without a password is rejected with 400, and existing passwordless links stop resolving, returning the standard 404. |
| `share_max_expiry_days` | `0` (off) | Caps link lifetime. Longer requests are clamped to it (§2). |
| `share_default_expiry_days` | `7` | Preselects the expiry in the share dialog. Cannot exceed the maximum. |

The two switches deserve their own words, because both could plausibly have
been "create-time only": enforced on new links, leaving old ones alone. They
are not. A switch that leaves existing links serving is not a switch, so
both are applied at the route layer where every public entry point passes
through:

- Disabling links is tested against each public route: `/s/{t}`,
  `/s/{t}/contents`, `/s/{t}/download` and `/verify` all 404, not just the
  two that are easy to remember.
- Requiring a password returns the same 404 for a passwordless link that a
  bogus token gets, so turning the policy on does not become a way to
  discover which tokens exist.

The page at `/s/{token}` honours the same switches. Without that, disabling
links would still render every file's name, size and expiry. A kill switch
that leaked metadata would only be half a kill switch.

---

## 5. File-drop links

A file-drop link is a folder link created with `"allow_upload": true`. It is
the pattern for collecting files from people who will never have an account:
candidates, clients, vendors. The public page becomes a drop zone, "Send
files", and nothing else.

**Write-only, by construction.** The read routes are refused for a drop link:
listing the folder and downloading from it return the standard 404. Someone
submitting a file cannot see what anyone else submitted. The drop can never
be turned into a read by any combination of endpoints.

Two constraints at creation:

- **Only a folder can be a drop.** `allow_upload` on a file link is a 400:
  a file has no interior to drop into.
- **The feature must be switched on.** `share_allow_upload_links` defaults to
  `false`. With it off, creating a drop returns 403, and the upload endpoint
  itself returns 404. Drops created before the switch was turned off also
  stop accepting files.

A drop link can carry a password and an expiry like any other, and the
password applies to uploads too.

```bash
curl -X POST https://files.example.com/api/v1/s/{token}/upload \
  -F file=@submission.pdf
```

The anonymous side is deliberately narrow:

- **One bounded request, not a resumable session.** The resumable upload path
  keeps server-side state keyed by an upload ID. Exposing that to
  unauthenticated callers would let anyone hold storage open. A drop is one
  request that either lands whole or leaves nothing behind.
- **Rate limits.** 30 uploads per 10 minutes, counted per token *and* per
  client address. Both keys matter: per-token alone is defeated by spreading
  across links, per-address alone by a botnet.
- **A size ceiling, always.** The project's file-size limit applies, but a
  project configured as "unlimited" does not extend that to anonymous
  callers. Drops are capped at **2 GiB** regardless.
- **Quota enforced under a lock.** The project's storage quota is checked
  early, then decided authoritatively at publish time. A drop that would
  exceed it is refused with 507, and no orphan object is left behind.
- **Attribution.** The uploader is anonymous, so the file is attributed to
  whoever created the link. A drop has an owner who can be held accountable.

!!! warning
    A drop link is a standing invitation to the unauthenticated internet.
    Rate limits and the size cap bound a single abuser. Only the project's
    storage quota bounds the aggregate. Do not enable drop links on a project
    with no quota set.

---

## 6. What gets logged

Every link download writes a `share.access` audit row: anonymous, carrying
the token, the file name, the client IP and the user agent. Link creation,
revocation, and each grant or grant deletion are audited as `share.create`,
`share.revoke`, and `share.grant`. A drop upload is audited as
`share.upload`, with the actor recorded as `anonymous via share link …`.
Project admins can read these under the audit view.

Each request carries a trace ID, taken from an inbound `X-Trace-ID` header if
one is present, otherwise generated. It appears in the request log and in
share-specific warnings, notably interrupted downloads and counter-write
failures. Given a support complaint about a download, the trace ID is the
string that correlates the audit row, the request log and the warning.
Prometheus exposes the outcome mix as
`filemonk_share_access_total` (`success`, `not_found`, `rate_limited`) and
`filemonk_share_password_attempts_total` (`success`, `failure`, `missing`,
`rate_limited`). A spike in `rate_limited` is someone guessing at
password-protected links.

---

## 7. Sharing with people: grants

![Granting access to a person or group, with the role picker](../screenshots/06-share-dialog.png)

A grant gives a **user or a group** a **role** over a **file or folder**.
Groups (managed by an admin) let a whole team receive one grant. Membership
is resolved at access time, so adding someone to the group gives them the
share without touching it.

### Roles

The roles are the same vocabulary as project membership, minus the tiers that
make no sense on a single resource:

| Role | Can | Typical use |
|---|---|---|
| `viewer` | View, download | The default, read-only access |
| `uploader` | View, download, **upload**, create folders, but no rename or delete | A drop-box: another team may add files but cannot make yours disappear |
| `editor` | View, download, upload, and create, rename and delete files and folders inside the share | Full collaboration |

`admin` is not a shareable role, and it is rejected rather than silently
downgraded: a grant delegates access to one resource, and the admin tier is
about the *project*: members, deletion, audit. Nothing a grant covers could
use it. If a role is omitted the grant is `viewer`.

A share role is not a project role with a smaller number attached. It carries
only the actions the shared-resource API implements, so a share `editor` has
no project metadata, membership, audit, move, or trash permission whatever the
grant says. [RBAC](rbac.md) lists the scope rules.

### The grant root

An `editor` may rename and delete folders **inside** the share, including ones
it created. It may rename the granted folder itself, because a grant binds to
a folder id rather than a path, so renaming cannot detach it.

It may **not delete the granted folder**. That would destroy the shared
resource, take the grantee's own access with it, and leave them unable to undo
either: no share role carries a trash permission, so only a project admin can
restore it. The rule in one line: a grantee has full authority inside the
share and none over the share itself.

The refusal covers the whole subtree, not just the folder named in the
request. A delete trashes everything below its target, so a folder is refused
when anything beneath it was granted to the same person in its own right.
Without that, deleting a parent would destroy a separately shared folder that
the grantee is refused when they name it directly.

Every write through a share carries this guarantee, not only renames and
deletes: uploading into a folder, creating a folder in one, overwriting an
existing file, and deleting the source of a move all re-check inside the
transaction that writes. An upload's body, or the object copy behind a WebDAV
`COPY`, is exactly the window an attacker would hold open. Overwriting is
checked for **both** upload and delete, because it destroys what is there and
puts new content in its place, and either permission can go stale on its own.
Anonymous drops re-read their upload link, which is the only authority they
have. Reads are settled when they happen and are not re-checked, because a copy
of bytes already served cannot be unserved.

The line is drawn at authority that **depends on where a resource sits**. A
grant covers a subtree, so moving a resource changes who may touch it, and the
caller can hold a request open across that move. Project membership is not like
that: a member's authority does not change when a folder moves, so the project
routes decide once. Revoking someone's membership while a request of theirs is
in flight does not stop that request, which is true of every request in the
system and is not specific to sharing. Resumable uploads and version restores
are gated on project-scope permissions, so they sit on that side of the line.

File renames and deletes through a share carry the same guarantee. A grant
reaches a file through the folder it sits in, so the file leaves that reach
either by moving itself or by its folder moving; both are serialized before
the check runs, and a rename writes the name alone rather than the folder and
expiry its caller last read.

Both rules are re-evaluated **inside the transaction that does the write**,
under the same lock a move takes, and not only when the request arrives. A
grant covers a subtree, so a folder that leaves that subtree stops being the
caller's to change; a check made before the write describes a tree that may
have moved since, and the gap between the two is long enough to exploit if you
can hold a request open. A folder moved out of the grant mid-request, or a
separately granted folder moved into a subtree being deleted, is therefore
seen and refused with `403`.

The rule follows the resource, not the endpoint. WebDAV authorizes against the
same union of project and share permissions, so a project viewer who also
holds an editor grant reaches the granted folder there too; that surface
applies the same rule. Someone with `folder.delete` over the whole project is
exempt, because they are not a grantee and could delete the folder through the
project routes anyway.

A grant whose folder has been trashed confers nothing. Trashing keeps a
folder's path and the uniqueness rule over paths covers only live folders, so
the path can be reused; a grant that kept matching by path would hand its
holder a subtree nobody shared with them.

Where grants overlap, such as a folder grant and a file grant or user and
group memberships, effective permissions are the **union** of all matching
roles (including custom share roles).

### Scoping and inheritance

A folder grant covers the granted folder **and everything beneath it**. A
grant on `/reports` authorizes `/reports/2026/q3`. A grant on
`/reports/2026` does not authorize `/reports`. A grant deeper than the
target you are touching does not help. Only grants at or above it count. A
grant on a project's root folder covers its entire tree.

Grants are scoped to the owning project. The grant row records the project,
and every access check is constrained to it, so a folder with the same path
in another project is unaffected. The check matches real containment, not a
path string that happens to look similar.

### What a grantee can do

Grantees are not project members, so they never pass through the project
middleware. Their whole surface is `/api/v1/shared` and the "Shared with me"
pages (`/shared`, `/shared/folders/{id}`), and each handler authorizes from
the grant alone. Instance administrators follow their grants on `/shared`
routes rather than bypassing them. Refused reads on `/api/v1/shared/*` return
`404` so callers cannot probe whether a file or folder ID exists.

| Action | Route | Role required |
|---|---|---|
| List what was shared with you | `GET /api/v1/shared` | any |
| Browse a shared folder | `GET /api/v1/shared/folders/{id}` | any |
| File metadata | `GET /api/v1/shared/files/{id}` | any |
| Download | `GET /api/v1/shared/files/{id}/download` | any |
| Download folders or selection as ZIP | `GET /api/v1/shared/download-zip?item=...` | any (1 to 200 items) |
| Upload into a shared folder | `POST /api/v1/shared/folders/{id}/files` | `uploader`+ |
| Create a subfolder | `POST /api/v1/shared/folders/{id}/folders` | `uploader`+ |
| Rename a file | `PATCH /api/v1/shared/files/{id}` | `editor` |
| Delete a file | `DELETE /api/v1/shared/files/{id}` | `editor` |
| Rename a folder | `PATCH /api/v1/shared/folders/{id}` | `editor` |
| Delete a subfolder (not a grant root) | `DELETE /api/v1/shared/folders/{id}` | `editor` |

ZIP selections through share grants use the same entry, size, and preparation
limits as public folder links. If you select a folder and its descendants, the
archive includes each entry once under the selected ancestor.

The write path stays inside the share by construction: subfolders are always
created *under* the shared folder (covering them with the grant), and
renaming is all a grant offers. Moving a file or folder would take it to a
path the grant may not cover. Deleting sends the file or subfolder to the
**trash**, like every other delete, so a collaborator's mistake is recoverable
the same way a member's is. If the destination folder disappears mid-upload,
the upload returns `409`.

Uploads through a grant obey the project's file-size limit (with the same
2 GiB ceiling when the project is unlimited), are charged against the
project's quota under a lock, and inherit the folder's retention. A share is
not a way around a project's lifetime policy. Grant downloads redirect to the
same 2-minute presigned URL used for anonymous share downloads (see §3). This
surface is authenticated and audited per user, but the server does not widen
the window for it.

Deleting a grant (`DELETE /api/v1/projects/{slug}/shares/{id}`) removes it
outright. The grantee's access ends with the row. A mounted WebDAV drive
requires project membership (`project.read`) to enter the project, so a
grantee who is not a project member uses `/shared` instead. For a project
member who also holds a share grant, WebDAV evaluates the union of both and
applies the same grant-root protection.

---

## 8. The traps, in one place

- **A link's token is the credential.** No password means the URL alone
  grants access, to whoever ends up holding it, for as long as the link
  lives. Set an expiry on anything you send broadly.
- **`share_require_password` has teeth retroactively.** Turning it on kills
  every existing passwordless link, not just new creations. That is the
  point. But if the instance already sent links around, expect them to die
  the moment the policy lands.
- **Expiry is clamped, never rejected.** A caller asking for a year on a
  7-day instance gets a 7-day link and a 200. Read the returned
  `expires_at`, always.
- **Download counts can undercount.** With no limit set, a counter failure
  logs (with trace ID) rather than failing the download.
- **Revocation leaves a 2-minute window** on every presigned-redirect
  download, anonymous or through a grant. Nothing the server holds can
  revoke a URL already handed out. The window is the compromise.
- **Any editor can revoke any link** in the project (§2).
- **Enable drop links only where a quota exists** (§5).
