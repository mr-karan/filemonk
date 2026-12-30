---
title: REST API
description: >-
  Use the FileMonk JSON API: sign in or use a token, read responses and errors, and
  find the main endpoints, with curl examples.
---

# REST API

FileMonk serves a JSON API, WebDAV and the web UI from one binary. This page
documents the JSON API: how to authenticate, what responses look like, and
the main routes under `/api/v1`. The [OpenAPI 3.1 document](https://github.com/mr-karan/filemonk/blob/main/openapi.yaml)
lists every route and can be imported into API tools. Details that matter, such as which role may call
what and which status a failure returns, come from the route table in
`internal/app/app.go`. WebDAV is documented separately in
[WebDAV](webdav.md), and the upload protocol for large files in
[Resumable uploads](resumable-uploads.md).

---

## 1. Base URL and versioning

All endpoints live under a single prefix:

```
http://localhost:8080/api/v1/projects
```

The host is whatever `server.base_url` says in production. Anything listening
on the port works in development. The `v1` prefix is the whole versioning
story: no content negotiation, no other version. A `v2` would be mounted
alongside, not instead. Bodies are JSON unless the endpoint says otherwise
(`multipart` on the single-request upload paths, `application/offset+octet-stream` for
TUS chunks). Routes match with and without a trailing slash: `/api/v1/projects`
and `/api/v1/projects/` are the same call.

---

## 2. Authentication

There are three ways to authenticate a caller. They differ in how the token
was obtained, not in what it can do once presented.

### Password login (JWT pair)

```
POST /api/v1/auth/login
{"email": "you@example.com", "password": "..."}
```

Returns an access token and a refresh token:

```json
{
  "status": "success",
  "data": {
    "access_token": "eyJ...",
    "refresh_token": "...",
    "expires_in": 900,
    "user": { "id": "...", "email": "you@example.com", "name": "...", "is_admin": false }
  }
}
```

The access token is a JWT with a short life, 15 minutes by default
(`auth.access_token_expiry`). The refresh token is opaque, stored server-side,
and lives for 7 days by default (`auth.refresh_token_expiry`). A wrong email
or password is one answer, `401 invalid email or password`, whether the
account exists or not.

Send it on every call:

```bash
Authorization: Bearer <access_token>
```

When the access token expires, exchange the refresh token for a new token
pair. Save the returned refresh token for the next exchange.

```
POST /api/v1/auth/refresh
{"refresh_token": "..."}
```

`POST /api/v1/auth/logout` with a refresh token ends the session it belongs to and
returns `204`. A token that was already replaced also works. Other sessions stay
signed in, and the session's access token works until it expires. A password change
or recovery invalidates access tokens immediately.

### Personal access tokens (PATs)

To run a script as yourself, create a personal access token.

```
POST /api/v1/tokens
{"name": "backup script", "project_slug": "reports", "expires_at": "2027-01-01T00:00:00Z"}
```

`expires_at` is optional RFC3339. Without it, the token does not expire. The
response shows the token exactly once. FileMonk stores its hash.

- `project_slug` limits the token to one project and its WebDAV mount. Omit
  it to use the projects and share grants available to the account.
- `read_only` defaults to `true`. Send `false` to allow writes permitted
  by the account's roles.
- `admin` defaults to `false`. An instance administrator can set it to
  `true` on a token without a project restriction. Instance admin endpoints
  require this scope and an owner who is still an instance administrator.

Sign in with a password or identity provider to manage tokens. Personal access
tokens cannot create, list, or revoke tokens.

![Managing scoped personal access tokens at /tokens](../screenshots/14-tokens.png){ width="1760" height="800" }

The creation response includes the token and its metadata.

```json
{
  "status": "success",
  "data": {
    "token": "fm_pat_XXXXXXXX...",
    "pat": { "id": "...", "name": "backup script", ... }
  }
}
```

Every PAT starts with `fm_pat_`. Use it as a Bearer token exactly like a JWT.
An [AI agent](../guides/agents.md) signs in at `/mcp` with the same token.
`GET /api/v1/connected-apps` lists the apps that signed in there without one, and
`DELETE /api/v1/connected-apps/{id}` disconnects one.
The `fm_pat_` prefix selects the PAT lookup. Other bearer tokens are validated
as JWTs. `GET /api/v1/tokens` lists yours
(paginated), `DELETE /api/v1/tokens/{id}` revokes one and returns `204`.
Revocation is immediate. Expiry is checked on every use.

To check a token in a script, call `GET /api/v1/auth/whoami`. It returns the account as
`user` and, for a request with a personal or service account token, the `token` with its
`project_slug`, `read_only`, `admin` and `expires_at`. Every token can call it.

### Service account tokens

For CI and shared jobs, [create a service account](../guides/service-accounts.md).
Sign in as an instance administrator with a browser session or a sign-in
JWT to manage its tokens. A PAT cannot manage tokens, even with admin scope.

| Method | Path | Result |
| --- | --- | --- |
| POST | `/api/v1/service-accounts` | Send a `name`. The response includes the account ID and a generated `email` for project membership and WebDAV. |
| POST | `/api/v1/service-accounts/{id}/tokens` | Send the same fields as for a personal token. Omit `admin` or set it to `false`. Copy `data.token` now. |
| GET | `/api/v1/service-accounts/{id}/tokens` | Lists token metadata, including expired and revoked tokens. Use `limit` and `offset` to page through results. |
| DELETE | `/api/v1/service-accounts/{id}/tokens/{tokenID}` | Revokes one token immediately and returns `204`. A token from another account returns `404`. |

Use the service account's ID for `{id}`. Use the token ID from `data.pat.id`
or the token list for `{tokenID}`. The API defaults to read-only access
without a project restriction or expiry. Set `project_slug` and `expires_at`
to limit access. The account must already have access to that project.

### Session cookie (the web UI)

Signing in through the browser sets two cookies instead: `fm_session` (the
JWT, short-lived) and `fm_refresh`. They are `HttpOnly` and `SameSite=Lax`, so
the UI's JavaScript calls `/api/v1` with no token at all. An `Authorization`
header takes precedence over cookies on authenticated API routes. When the
access cookie expires on a script call, the server sets
`X-FileMonk-Session: expired` on `401`, and the UI calls
`POST /api/v1/auth/session` to rotate `fm_refresh` and retries once. Safe
browser navigations (`GET` with `Sec-Fetch-Mode: navigate`, such as direct
downloads or PDF preview frames) renew in place.

The **Account** page at `/account` links to personal access tokens and lets users with a
local password change it. `PUT /api/v1/users/me/password` takes
`current_password` and `new_password`. It ends other sign-ins, and the browser
that made the change stays signed in.

### OIDC

`GET /api/v1/auth/providers` lists configured providers with their `name`,
`display_name`, and `login_url`.
The `/auth/login/{provider}` (accepting an optional same-site `next` path) and
`/auth/callback/{provider}` routes exist only when OIDC is configured, and are
for browsers, not API clients. The callback always responds with `303`: to the
`next` path on success, or to `/login?sso_error=<code>` on failure.

---

## 3. CSRF

Unsafe cookie requests require same-origin evidence. When supplied,
`Origin` or `Referer` must match the configured base URL the request was sent
to: `server.base_url`, or the matching entry in `server.additional_base_urls`. A browser can also supply
`Sec-Fetch-Site: same-origin` when those headers are absent. Requests from
other origins receive `403`.

API clients using bearer credentials can send requests without these
headers. Omit session cookies from those requests. Set `server.base_url` to
the origin browsers use to reach FileMonk.

---

## 4. Response envelope and errors

Every JSON response has a `status`. When it is `success`, `data` holds the result:

```json
{ "status": "success", "data": { "id": "...", "name": "Field photos" } }
```

`data` is an array for a list, and an empty list is `[]`:

```json
{
  "status": "success",
  "data": [ ... ],
  "page": { "total": 128, "limit": 50, "offset": 0 }
}
```

`page` is there when the response is one page of a longer list. Send `limit` and
`offset` as query parameters to read the others. Without them you get the first page,
usually 50 entries. A `limit` below 1 or above the maximum returns `400` and names the
maximum. Folder contents, search and shared items hold `folders` and `files`
in `data`, and `page` covers both.

An error has a `message` for people and an `error_type` for programs:

```json
{
  "status": "error",
  "message": "A file or folder with that name already exists",
  "error_type": "filename_conflict"
}
```

Compare `error_type`, not `message`: the text can change. A `404` names what is
missing, such as `folder_not_found`, or `route_not_found` when the URL matches no
endpoint. Some errors add details in `data`. For example, `file_type_not_allowed` lists
the `allowed_extensions`.

A JSON body with a field that the endpoint does not know returns `400` with
`unknown_field`, and `data.field` has its name. A value of the wrong type returns `400`
with the name in `data.field` too.

Every response has an `X-Trace-ID` header. The server log has the same ID, so include it
when you report a problem.

Status codes, and what they mean here:

| Code | Meaning |
|---|---|
| 200 | Success, with a `data` body |
| 201 | Created: projects, folders, tokens, uploads |
| 204 | Success with no body: deletes, logout, upload chunks |
| 400 | The request is malformed, or a field fails validation |
| 401 | No token, an expired one, or bad credentials |
| 403 | Authenticated but not allowed: missing permission, CSRF rejection, root folder mutation, grant-root deletion, or disabled share feature |
| 404 | Nothing at this path: unknown slug, resource in another project, or a refused read on `/api/v1/shared/*` (same answer, deliberately) |
| 405 | The endpoint exists, but not for this method. `Allow` lists the ones it takes |
| 409 | Conflict: name collision, a path that names a folder where a file is needed or the reverse, folder-move cycle, vanished shared-upload destination, stale `expected_revision_id`, or demoting/deleting the last active instance admin |
| 412/413 | TUS version mismatch / upload above the file-size ceiling |
| 415 | Disallowed file extension (`file_type_not_allowed`) or wrong TUS `Content-Type` |
| 429 | Rate limit tripped (see §8) |
| 500 | Server-side failure. The body names no internals |
| 507 | Storage quota would be exceeded (upload, trash restore, or revision restore) |

Two families do not use the JSON envelope: the TUS upload endpoints answer
with protocol headers and plain-text errors (that is the TUS protocol), and
file downloads either redirect (`307` to an S3 presigned URL, signed for two
minutes) or stream the bytes with a `Content-Disposition` (local backend).

---

## 5. Roles

Project routes check typed permissions from `internal/authorization/actions.tsv`
via `RequireAction`. Instance routes check `is_admin`.

| Role | Permissions |
|---|---|
| `viewer` | view, download |
| `uploader` | view, download, upload, create folders (share scope only) |
| `editor` | viewer actions, plus upload, rename, move (project scope), delete, edit metadata (project scope), share (project scope) |
| `admin` | editor actions, plus manage members, manage webhooks, purge trash, view audit, delete project |

Built-in project membership roles are `viewer`, `editor`, and `admin`.
Built-in share grant roles are `viewer`, `uploader`, and `editor`. Instance
administrators can also create custom project and share roles under
`/api/v1/admin/roles`. A grant covers one file or folder, and project-level
actions cannot be delegated through a share role. Instance administrators
bypass project permission checks on `/api/v1/projects/{slug}` routes, and
follow their share grants on `/api/v1/shared` routes.

---

## 6. Endpoint reference

"Member" below means any role, including `viewer`.

### Auth (public)

| Method | Path | Notes |
|---|---|---|
| GET | `/auth/providers` | Configured OIDC providers (`name`, `display_name`, `login_url`), or `[]` when none |
| GET | `/auth/capabilities` | `{"password_login": bool, "password_reset": bool}` |
| POST | `/auth/login` | Email + password → JWT pair |
| POST | `/auth/password-reset/request` | `{"email"}` → generic `202` whether the request is accepted, throttled, or for an unknown address |
| POST | `/auth/invite/redeem` | Single-use invitation or password-reset token + new password → JWT pair. Ends the account's other sessions and disconnects its apps |
| POST | `/auth/refresh` | Exchanges the refresh token for a new access and refresh token |
| POST | `/auth/session` | Renews browser cookies when needed. Returns `204` |
| POST | `/auth/logout` | Ends the session of the refresh token, returns `204` |
| GET | `/auth/login/{provider}` · `/auth/callback/{provider}` | OIDC browser flow (optional `next` on login; callback always redirects `303`), exists only when OIDC is configured |

### Users, tokens, service accounts, teams

| Method | Path | Who | Notes |
|---|---|---|---|
| GET | `/auth/whoami` | Any user or token | The account, and the token with its limits |
| GET | `/users/me` | Any user | The authenticated user |
| PUT | `/users/me/email-notifications` | Browser session or JWT | Set `enabled` to `true` or `false` for [optional emails](../deployment.md#optional-emails). Returns `204` |
| PUT | `/users/me/password` | User signed in with a local password | Changes the local password. Returns `204` |
| GET | `/users/me/folder-watches` | Any person | The folders you [watch](../features/uploads.md#watch-a-folder). One you can no longer open has `can_open: false` and no name |
| PUT | `/users/me/folder-watches/{folder_id}` | Any person who can open the folder | `{"include_subfolders": true}` → `204`. `409` without a mail relay, or if you already watch 100 folders |
| DELETE | `/users/me/folder-watches/{folder_id}` | Any person | Stops watching. Returns `204` |
| GET | `/users/search?q=` | Any user | By name or email, for pickers |
| GET/POST | `/users` · GET/PATCH/DELETE `/users/{id}` | Instance admin | POST also issues an invite token. Demoting or deleting the last active instance admin returns `409` |
| POST | `/users/{id}/invite` | Instance admin | Returns `201` with an invitation link for pending accounts, or `200` after emailing a reset link to a joined account. Returns `409` for deactivated accounts or when a joined account needs SMTP |
| DELETE | `/users/{id}/identity` | Instance admin | Unlinks a user's SSO identity so a new verified sign-in can relink. Returns `204` (or `404` when none is linked) |
| GET/POST | `/tokens` · DELETE `/tokens/{id}` | Any user | Own PATs only |
| GET/POST | `/service-accounts` · GET/PATCH/DELETE `/service-accounts/{id}` | Instance admin | List, create, get, rename, or delete accounts |
| GET/POST | `/service-accounts/{id}/tokens` · DELETE `/service-accounts/{id}/tokens/{tokenID}` | Signed-in instance admin | List, issue, or revoke tokens |
| GET | `/groups`, `/groups/{id}`, `/groups/{id}/members` | Any user | Teams |
| POST/PATCH/DELETE | `/groups…`, `/groups/{id}/limits`, `/groups/{id}/projects…` | Instance admin | Team management and quotas. Add a member by `email` or `user_id`, and a project by `project_slug` or `project_id` |

### Projects

| Method | Path | Role | Notes |
|---|---|---|---|
| GET/POST | `/projects` | Any user | The creator becomes project admin. The instance chooses the storage backend. |
| GET | `/projects/{slug}` | Member | Includes file count and storage used |
| PATCH | `/projects/{slug}` | `project.update` | Quota and team changes also require instance admin. `null` in `storage_quota_bytes`, `default_ttl_days` or `owner_group_id` removes the value. Storage is configured for the instance. |
| DELETE | `/projects/{slug}` | `admin` | Objects are queued for deletion after a grace period |

### Members

| Method | Path | Role |
|---|---|---|
| GET | `/projects/{slug}/members` | Member |
| POST | `/projects/{slug}/members` · PATCH/DELETE `/{user}` | `admin`: add by `email`, change the role, remove. `{user}` is the member's email or user ID |

### Folders and files

| Method | Path | Role | Notes |
|---|---|---|---|
| GET | `/projects/{slug}/folders?path=` | Member | A folder with its contents. Without `path`, the top of the project. See [large folders](#large-folders) |
| GET | `/projects/{slug}/folders/tree` | Member | Three levels from the top, or the direct children of `parent_path` or `parent_id` |
| POST | `/projects/{slug}/folders` | `folder.create` | `{"path", "create_parents"?, "default_ttl_days"?}`, or `{"name", "parent_id"?, "default_ttl_days"?}` |
| PATCH | `/projects/{slug}/folders?path=` | One for each change | `name` needs `folder.rename`, `parent_path` or `parent_id` needs `folder.move`, and `default_ttl_days` or `clear_ttl` needs `folder.retention.edit`. `403` on the project root, `409` for a move into its own subtree |
| DELETE | `/projects/{slug}/folders?path=` | `folder.delete` | The folder goes to the trash with everything in it (`403` on the project root) |
| POST | `/projects/{slug}/files` | `file.upload` | [Upload a file](#single-request-upload) |
| GET | `/projects/{slug}/files?path=` | Member | File metadata |
| GET | `/projects/{slug}/files/download?path=` | `viewer`+ | `307` to a presigned URL, or the file itself |
| PATCH | `/projects/{slug}/files?path=` | One for each change | `name` needs `file.rename`, `folder_path` or `folder_id` needs `file.move`, and `metadata`, `ttl_days`, `expires_at` or `clear_ttl` needs `file.metadata.edit` |
| DELETE | `/projects/{slug}/files?path=` | `file.delete` | Moves the file to the trash |
| GET | `/projects/{slug}/download-zip` | `file.download` | A ZIP archive of 1 to 200 files and folders. Repeat `path=Reports/2026`, `item=file:<uuid>` or `item=folder:<uuid>` for each |
| GET | `/projects/{slug}/files/{id}/activity` | `admin` | Per-file audit entries |
| GET | `/projects/{slug}/files/{id}/revisions` | Member | Version history: uploader, time, size, checksum |
| GET | `/projects/{slug}/files/{id}/revisions/{revisionID}/download` | `viewer`+ | Download one historical version |
| POST | `/projects/{slug}/files/{id}/revisions/{revisionID}/restore` | `editor`+ | `{"expected_revision_id"}` required. Publishes the version as the new current one |
| GET | `/projects/{slug}/search` | Project file/folder read | Name and metadata filters, `folder_path` or `folder_id`, paging |
| GET | `/projects/{slug}/search/uploaders` | Project file/folder read | People with live files, for the uploader filter |

Every row with `?path=` also takes an ID in the URL instead, such as `/files/{id}`,
`/files/{id}/download` or `/folders/{id}`.

Project selections, share grant selections, and public folder links support
up to 10,000 ZIP entries and 10 GiB of uncompressed file data. Preparation has
a 10-second deadline. The server returns JSON with status `422` if any limit
is exceeded. A selection that includes a folder and its descendants includes
each entry once, under the selected ancestor.

### Paths

A path starts at the project root: `Reports/2026` or `Reports/2026/q1.pdf`. A slash at
the start makes no difference, and `/` is the root. Names are case-sensitive. Encode a
path in a URL, as `--url-query` (curl 7.87 and later) does here:

```bash
API=https://files.example.com/api/v1/projects/marketing

# Download a file.
curl --fail-with-body -L -H "Authorization: Bearer $FILEMONK_TOKEN" \
  --url-query 'path=Reports/2026/q1.pdf' -o q1.pdf "$API/files/download"

# Move it, and give it a new name.
curl --fail-with-body -X PATCH -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"folder_path": "Archive", "name": "2026-q1.pdf"}' \
  --url-query 'path=Reports/2026/q1.pdf' "$API/files"
```

To create a folder, send its path in the body:

```bash
curl --fail-with-body -X POST -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"path": "Reports/2026/Q1", "create_parents": true}' "$API/folders"
```

With `create_parents`, the request also creates `Reports` and `2026` if they are
missing. If the folder already exists, it returns `200` with that folder instead of
`409`, unless you also send `default_ttl_days`.

Files and folders in project responses have their full `path`.

| `error_type` | Meaning |
|---|---|
| `file_not_found`, `folder_not_found` | Nothing is at the path. `message` has the path |
| `entry_not_found` | The same, where a file or a folder would do |
| `not_a_file`, `not_a_folder` | `409`: the path names the other kind |
| `revision_conflict`, `folder_moved` | `409`: someone changed or moved it, or the folder you move it to, during a `PATCH` or `DELETE` by path. Nothing changed |

Looking something up by path needs permission to read it, `file.read` or `folder.read`.
Uploads are the exception, so a script that can only upload can still name a folder.

### Large folders

`GET /projects/{slug}/folders`, `/projects/{slug}/folders/{id}`,
`/shared/folders/{id}`, and `/s/{token}/contents` return the whole folder in one
answer up to 10,000 entries, counting its direct subfolders and files. Above that
they return `400`, never a partial list. Read a larger folder in pages:

```bash
curl -H "Authorization: Bearer $FILEMONK_TOKEN" \
  'https://files.example.com/api/v1/projects/marketing/folders?path=Scans&limit=1000&offset=0'
```

`limit` is 1 to 1,000, and `offset` needs a `limit`. Other values return `400`.
Folders come first, then files, and both arrays share the limit. `page.total` counts the
whole folder. Add `limit` to `offset` until it reaches `page.total`. Entries added or
removed between two requests can shift the pages.

Names sort as the database sorts them, so `scan-10` comes before `scan-2`. The
project page sorts numbers by value.

`/projects/{slug}/folders/tree` returns `400` above 10,000 folders. Read one level
at a time with `parent_path`, or list a folder with more subfolders than that in
pages.

The browser and WebDAV open larger folders. A ZIP download holds up to 10,000
entries.

### Project search

The project browser and search API apply filters before pagination. Combine any
of these URL parameters:

| Parameter | Meaning |
|-----------|---------|
| `q` | Literal filename substring, at most 200 bytes |
| `type` | `file` or `folder`. Omit the parameter for both |
| `mime` | Exact MIME type, such as `application/pdf`, or a family such as `image/*` |
| `uploader` | Uploader UUID |
| `modified_from`, `modified_to` | Inclusive UTC calendar dates, `YYYY-MM-DD` |
| `min_size`, `max_size` | Inclusive nonnegative file sizes in bytes |
| `folder_path` or `folder_id` | Limit results to a project folder and its descendants |
| `limit` | Page size, default 50, maximum 200 |
| `offset` | Number of matching entries to skip, maximum 9,999 |
| `search=1` | Explicitly search without a name or metadata filter |

MIME, uploader, and size filters return files only. Combining them with
`type=folder` returns 400. Invalid dates, UUIDs, sizes, pagination values, and
reversed ranges also return 400. The API requires a filter or `search=1`.

`data` contains `files` and `folders`. Both arrays share one page. Folders sort first, followed by files. Each group sorts by lowercase
name, original name, then ID. `page.total` counts all matches, including when the
requested page is empty. Browsing stops at 10,000 results. Narrow the filters to
find entries beyond that limit. Each search has a five-second database deadline.

Search requires project-wide file and folder read permissions. A resource grant
alone does not authorize project-wide search. Trashed and expired files are
excluded. Permissions are checked on each request.

The browser keeps filters and pagination in the URL. Each active filter has a
clear link, and **Clear all** returns to the current folder. The uploader filter
lists up to 100 people with live files in this project.
Search results use the server's order. A folder with more than 200 entries is
shown 200 at a time and sorted by the server, with `sort` (`name`, `size`, or
`modified`), `dir`, and `page` in the page URL. The API pages differently, see
[large folders](#large-folders).

### Single-request upload

`POST /projects/{slug}/files` accepts `multipart/form-data` and requires
`file.upload`. Uploads are subject to the project's effective file size and
storage limits.

```bash
curl --fail-with-body -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -F file=@report.pdf -F folder_path=Reports/2026 -F create_parents=true \
  https://files.example.com/api/v1/projects/marketing/files
```

| Field | Meaning |
|---|---|
| `file` | The file, once per request |
| `folder_path` | Destination folder, such as `Reports/2026`, from the project root. Without a folder, the file goes to the root |
| `folder_id` | Destination folder by UUID, instead of `folder_path` |
| `create_parents` | `true` creates the folders of `folder_path` that are missing, up to 20. This needs `folder.create`. Without it, a missing folder returns `404` with `folder_not_found` |
| `conflict_policy` | What to do when the name is taken: `error` (default), `skip`, `keep_both`, or `replace` |
| `expected_revision_id` | With `replace`: return `409` with `revision_conflict` unless this is the current version |
| `ttl_days`, `clear_ttl` | File lifetime. See [File lifetimes](../features/storage.md#file-lifetimes) |

An unknown field returns `400` with `unknown_field`, and `data.allowed_fields` lists
the fields you can send.

On a collision, `error` returns `409` with `filename_conflict` and `skip` returns `409`
with `upload_skipped`. The `Upload-Conflict` header holds the same value. `keep_both`
chooses an available numbered filename. `replace` adds a new version to the existing
file and needs `file.delete` too. If the content and its type are the same as the
current version, `replace` keeps that version and returns `200`, so you can run the
same upload again without filling the version history.

A new file or version returns `201` with the file in `data`, including
its `id`, `revision_id`, final `name`, and `path`.

### Uploads (TUS)

Every TUS request requires `file.upload`. Read-only personal access tokens
receive `403` on all TUS endpoints, including `HEAD` and `OPTIONS`.

| Method | Path | Notes |
|---|---|---|
| POST | `/projects/{slug}/upload` | Create a session with `Tus-Resumable: 1.0.0`, `Upload-Length`, `Upload-Metadata` → `201` + `Location` |
| HEAD | `/projects/{slug}/upload/{id}` | Current `Upload-Offset`. Resume from here. At full size, `X-File-Id` appears only if publication finished before this request answered. Otherwise poll again |
| PATCH | `/projects/{slug}/upload/{id}` | `application/offset+octet-stream` at `Upload-Offset` → `204` with `Upload-Offset`. The final chunk carries `X-File-Id` only when publication finishes inside the request's ten-second wait, otherwise poll `HEAD` |
| DELETE | `/projects/{slug}/upload/{id}` | Cancel and clean up |

A client must not assume `X-File-Id` is present on the final `PATCH`. A large
upload can take longer to publish than the ten-second wait, in which case the
header is absent and the client polls `HEAD` until it appears. When every byte
is already staged, `HEAD` can restart publication after an interruption.

Sessions expire after 24 hours. Metadata keys are base64: `filename`
(required), `folder_path` or `folder_id`, `create_parents`, `content_type` or `filetype`,
`ttl_days`, `clear_ttl`, `conflict_policy`, `replace_file_id`, `expected_revision_id`.

`conflict_policy` decides what happens when the planned name already exists in
the destination folder:

| Value | Behavior |
|---|---|
| `error` (default) | `409` with `Upload-Conflict: filename_conflict` |
| `skip` | `409` with `Upload-Conflict: upload_skipped` |
| `keep_both` | Publishes under the next free numbered name, such as `report (1).pdf` |
| `replace` | Adds a new version to the file with that name. It also needs `file.delete`. Send `expected_revision_id` to fail if someone else changed the file first |

[Resumable uploads](resumable-uploads.md) describes the protocol. For
revision listing, historical downloads, restore, and the mechanics of a
`replace` upload, see [Version history](../features/versions.md).

### Trash

| Method | Path | Role | Notes |
|---|---|---|---|
| GET | `/projects/{slug}/trash` | Member | What was deleted and is still recoverable, newest first. A trash above 10,000 entries returns `400` without `limit` |
| POST | `/projects/{slug}/trash/{id}/restore` | `editor`+ | Returns the name it came back under (it changes on collision) |
| DELETE | `/projects/{slug}/trash/{id}` | `admin` | Purge now. Objects are removed after the grace period |

Without `limit`, the response has every trash entry. With `limit` (1 to 1,000) and
`offset`, it has one [page](#4-response-envelope-and-errors) of them.

### Webhooks

These routes need `webhook.manage` and return `404` while
[`webhooks.enabled`](../configuration.md#webhooks) is off. Personal workspaces have no webhooks.
[Webhooks](../guides/webhooks.md) describes the request and its signature.

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/projects/{slug}/webhooks` | The project's webhooks, without their secrets |
| POST | `/projects/{slug}/webhooks` | `{"url", "event_types"}` → `201`. Copy `data.secret` now. A project can have 5 |
| PATCH | `/projects/{slug}/webhooks/{id}` | Any of `url`, `event_types` and `enabled`. Turning a webhook off cancels its waiting deliveries |
| DELETE | `/projects/{slug}/webhooks/{id}` | Also deletes its delivery history |
| POST | `/projects/{slug}/webhooks/{id}/secret` | Replaces the secret. Copy `data.secret` now. The old one also signs until `previous_secret_expires_at`, 24 hours later |
| POST | `/projects/{slug}/webhooks/{id}/resume` | Resumes a webhook that was paused after 24 hours without a success |
| GET | `/projects/{slug}/webhooks/{id}/deliveries` | The last 30 days, newest first. `status` is `waiting`, `delivered`, `failed` or `not_sent` |
| POST | `/projects/{slug}/webhooks/{id}/deliveries/{delivery_id}/retry` | Queues a `failed` or `not_sent` delivery again. Returns `204` |

Event types: `file.uploaded`, `file.version_created`, `file.renamed`, `file.moved`,
`file.copied`, `file.trashed`, `file.restored`, `file.purged`, `folder.created`,
`folder.renamed`, `folder.moved`, `folder.trashed`, `folder.restored`, and
`folder.purged`.

### Sharing

| Method | Path | Role | Notes |
|---|---|---|---|
| GET/POST | `/projects/{slug}/shares` · DELETE `/{id}` | `editor`+ | Direct grants to people and teams for a file or folder. See [the examples](../features/sharing.md#from-a-script) |
| GET/POST | `/projects/{slug}/share-links` · DELETE `/{id}` | `editor`+ | Public `/s/{token}` URLs, for what you can read and download yourself, or upload to for a file drop, with password, expiry, download cap, file-drop mode. Only the `POST` response has the `token` and the full `url` |
| GET | `/shared` | Any user | Everything shared with me, across projects (paginated) |
| GET | `/shared/files/{id}` · `/{id}/download` · `/shared/folders/{id}` | Grantee | Metadata, bytes, folder contents. Refused reads return `404` |
| GET | `/shared/download-zip` | Grantee | Takes 1 to 200 `item=file:<uuid>` or `item=folder:<uuid>` values to stream a ZIP archive |
| POST | `/shared/folders/{id}/files` | `uploader` grantee | **Multipart** upload, field `file`. Returns `409` if the destination folder disappears mid-upload |
| POST | `/shared/folders/{id}/folders` | `uploader` grantee | |
| PATCH/DELETE | `/shared/files/{id}` | `editor` grantee | |
| PATCH | `/shared/folders/{id}` | `editor` grantee | Rename (`name` only; no move through a share) |
| DELETE | `/shared/folders/{id}` | `editor` grantee | Trashes the subtree. `403` if the subtree holds a folder granted to the caller |

### Public share links (no auth)

| Method | Path | Notes |
|---|---|---|
| GET | `/s/{token}` | What the link points at |
| POST | `/s/{token}/verify` | Checks `{"password": "…"}` and returns `data.valid`. A correct password sets a 15-minute `fm_share_unlock` cookie for the link |
| POST | `/s/{token}/upload` | **Multipart** drop into a folder link, field `file` |
| GET | `/s/{token}/download` · `/contents` · `/files/{id}/download` | The linked file (folders zip), folder contents |

Folder paths in `/contents` start at the shared folder. For password-protected links, send the unlock cookie or the
`X-Share-Password` header when accessing link metadata, contents, downloads,
or uploads. File-drop links (`allow_upload`) return `404` on the read routes
for files and folder contents.

### Administration

| Method | Path | Notes |
|---|---|---|
| GET | `/admin/status` | Health, server, and totals for storage, the database, activity and people. Answers `200` also when something is wrong: read `health.healthy` |
| GET | `/admin/jobs` · `/{id}` · `/{id}/runs` | Background job status and history |
| POST/PATCH | `/admin/jobs/{id}/run` · `/{id}` | POST triggers now. PATCH sets `{"enabled": bool}` |
| GET | `/admin/roles` · `/admin/roles/permissions` | Custom project/share roles, and the permissions valid for a scope |
| POST/PATCH/DELETE | `/admin/roles` · `/{id}` | Create, change, or delete a custom role. `PATCH` keeps the fields you leave out. Built-in roles are immutable |
| GET/PUT | `/admin/settings` · GET `/admin/settings/system` | Runtime settings, stored in the database. Bootstrap config, redacted |
| GET/POST | `/admin/settings/storage…` · PUT `/{id}` · PUT `/{id}/credentials` | Storage locations. Credentials never come back out |
| GET/PUT/DELETE | `/admin/settings/smtp` | The mail relay configuration. Never returns the stored secret |
| GET | `/admin/settings/smtp/recipients` | Preview who a test message would reach |
| POST | `/admin/settings/smtp/test` | Send a test message through the configured relay |
| GET | `/projects/{slug}/audit` | Project audit log (`admin` role, filters `action`, `user_id`, `from`, `to`). `from` and `to` are RFC 3339 times. An invalid filter returns 400 |

All instance-admin only except the last, which needs the project `audit.read`
permission. The project **Audit** page at `/p/{slug}/audit` uses the same permission.
Health and metrics live outside the API: `GET /health/live`, `/health/ready`,
`/metrics`. See [Monitoring](../operations/monitoring.md).

---

## 7. Examples

Against a development stack on `:8080` (the compose default). `jq` pulls fields
out of the envelope.

**Log in and keep the token:**

```bash
TOKEN=$(curl -s http://localhost:8080/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"devpass123"}' | jq -r .data.access_token)
```

**Create a project:**

```bash
curl -s -X POST http://localhost:8080/api/v1/projects \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Field photos","storage_quota_bytes":53687091200}'
```

`201` with the project in `data`. The slug is generated from the name
(`field-photos`) unless you pass one. The same slug twice is `409`.

**List the project root:**

```bash
curl -s http://localhost:8080/api/v1/projects/field-photos/folders \
  -H "Authorization: Bearer $TOKEN" | jq .data.files
```

**Upload a file into a folder, and create the folder if it is missing:**

```bash
curl -s http://localhost:8080/api/v1/projects/field-photos/files \
  -H "Authorization: Bearer $TOKEN" \
  -F file=@report.pdf -F folder_path=Reports/2026 -F create_parents=true
```

`201` with the file in `data`. Its `path` is `/Reports/2026/report.pdf`.

**Upload a large file (TUS, two steps):**

```bash
SIZE=$(stat -c%s report.pdf)
META="filename $(printf %s report.pdf | base64),filetype $(printf %s application/pdf | base64)"

LOC=$(curl -s -o /dev/null -D - -X POST \
  http://localhost:8080/api/v1/projects/field-photos/upload \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Tus-Resumable: 1.0.0' \
  -H "Upload-Length: $SIZE" \
  -H "Upload-Metadata: $META" \
  | awk 'tolower($1)=="location:"{print $2}' | tr -d '\r')

curl -s -D - -o /dev/null -X PATCH "http://localhost:8080${LOC}" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Tus-Resumable: 1.0.0' \
  -H 'Upload-Offset: 0' \
  -H 'Content-Type: application/offset+octet-stream' \
  --data-binary @report.pdf
```

The first call returns `201` and a `Location` path, host-relative, so prefix
your base URL. The PATCH returns `204` with `Upload-Offset: <size>`. The
`X-File-Id: <file uuid>` header appears only if the server finished
publishing the file within the request's ten-second wait. A large upload can
take longer than that, so a client must not assume the header is present.
Poll `HEAD` until it appears.

**Upload to a folder that is shared with you**, with an `uploader`-or-better grant:

```bash
curl -s -X POST http://localhost:8080/api/v1/shared/folders/$FOLDER_ID/files \
  -H "Authorization: Bearer $TOKEN" \
  -F file=@report.pdf
```

**Upload through a file-drop link**, without credentials:

```bash
curl -s -X POST http://localhost:8080/api/v1/s/$LINK_TOKEN/upload \
  -F file=@report.pdf
```

**Trash: list, restore, and purge:**

```bash
curl -s http://localhost:8080/api/v1/projects/field-photos/trash \
  -H "Authorization: Bearer $TOKEN"

curl -s -X POST http://localhost:8080/api/v1/projects/field-photos/trash/$ENTRY_ID/restore \
  -H "Authorization: Bearer $TOKEN"

curl -s -X DELETE http://localhost:8080/api/v1/projects/field-photos/trash/$ENTRY_ID \
  -H "Authorization: Bearer $TOKEN"
```

Restore returns `200` with the name the entry came back under. A collision
with something live means it was renamed, and the response says what it is
called now. Purge needs the project `admin` role. The bytes leave via the
deletion queue, not immediately.

---

## 8. Rate limiting and idempotency

There is no general API rate limit. The limits that exist are on the
endpoints anonymous traffic can reach, tracked per replica in process memory
(use a shared proxy rate limiter when running multiple replicas). The following
limits apply by default.

- Sign-in attempts: 10 failed attempts per client IP per 5 minutes, then `429`.
  Successful sign-ins do not count.
- Password reset requests: 10 per client IP per 5 minutes and 3 per account
  per 15 minutes. Throttled requests return the same `202` as accepted requests.
- Share-link passwords: 5 failed attempts per token per minute, then
  `429` until the window passes.
- Anonymous file drops: 30 uploads per link and 30 per client IP, each per 10
  minutes, then `429`. The first limit counts everyone who uses the link, and the
  second counts one address across all links. Drops through a password-protected link also pass the password
  check.

No endpoint takes an idempotency key. Retrying a create can produce a
duplicate or a `409`. Name collisions are the guard. The two operations
where retry semantics matter are covered another way: uploads are resumable
(HEAD the offset, PATCH from there, no retransmit), and destructive deletes
are reversible (trash first, purge deliberately).
