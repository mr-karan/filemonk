# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
FileMonk uses [semantic versioning](https://semver.org/spec/v2.0.0.html).

## v0.9.0 - 2026-12-30

Scripts can work with names: files and folders by path, people by email, and teams by
name. Every response of the REST API has the same shape.

This release does not change the database, and no setting has to change. **It changes the
REST API, so update your scripts together with the server.** The website, WebDAV, the MCP
endpoint and webhooks work as before, and so do resumable uploads that follow the
documentation. To go back to v0.8.0, start the old version again on the same database, and
the old scripts with it.

### Changed

- Every JSON response has a `status`, and `data` is always the whole result. For a list,
  `data` is an array, and `page` beside it has `total`, `limit` and `offset`:

  | Before | Now |
  |---|---|
  | `.data.data[]` | `.data[]` |
  | `.data.total`, `.data.limit`, `.data.offset` | `.page.total`, `.page.limit`, `.page.offset` |
  | `.error` | `.message` |
  | `.code` | `.error_type`, on every error |
  | `.allowed_extensions` and other error details | `.data.allowed_extensions` |

- A `404` names what is missing in `error_type`, such as `folder_not_found` or
  `project_not_found`. Moving a file or folder into a missing folder, or creating one
  there, returns `404` instead of `400`.
- An empty list is `[]`, never `null`. The trash is an array with and without `limit`.
- `GET /shared` returns `files` and `folders` as one list with one `page`, folders first.
  `limit` counts both. `file_total` and `folder_total` are gone.
- A ZIP listing (`?archive=list`) returns the entries as an array in `data`.
- An upload form with an unknown field, a repeated field or a second file gets a `400`.
  Before, FileMonk ignored them. This includes `ttl_days` on uploads to shared folders and
  file-drop links, which never had an effect.
- `clear_ttl` on `POST /projects/{slug}/files` must be `true` or `false`, and cannot be
  combined with `ttl_days`. Before, a value such as `True` was ignored and the file expired.
- One `PATCH` changes a file, and one changes a folder. It needs only the permissions for
  the fields you send. Before, it needed all of them. The narrower endpoints are gone:

  | Before | Now |
  |---|---|
  | `PATCH /files/{id}/name`, `/move`, `/metadata` | `PATCH /files/{id}` with the same body |
  | `PATCH /folders/{id}/name`, `/move`, `/retention` | `PATCH /folders/{id}` with the same body |

- A JSON body with a field that the endpoint does not know gets a `400` with
  `unknown_field`. Before, FileMonk ignored a misspelled field and reported success.
- A `limit` out of range gets a `400` that names the maximum. Before, some lists used a
  default instead, so a script that counted in its own steps could miss entries.
- A public link needs the permissions it gives: to read and download for a normal link, and
  to upload for a file drop. Before, a custom role with only `share.manage` could publish
  files that its members could not open. The built-in roles are not affected.
- An unknown URL under `/api/v1` gets a JSON `404` with `route_not_found`, and a wrong
  method gets a JSON `405`.
- Folder paths in the contents of a public link start at the shared folder. They used to
  show the names of the folders above it.
- Adding a member with a custom role returns the slug of that role. Before, `role` was
  `viewer`.
- Changing a custom role keeps the fields you leave out. Sending another `slug` or `scope`
  gets a `400`. Before, FileMonk ignored it.
- `clear_ttl` on a resumable upload must be `true` or `false`, and cannot be combined with
  `ttl_days`. The same holds for `clear_ttl` and `default_ttl_days` on a folder.
- Replacing a file with the same content through `POST /projects/{slug}/files` keeps the
  current version and returns `200`. Before, it added a version and returned `201`.

### Added

- Read, download, change and delete a file or folder by its path, such as
  `GET /projects/{slug}/files/download?path=Reports/2026/q1.pdf`. If someone moves or
  changes it during a change or delete, the request gets a `409` and does nothing.
- Uploads, including resumable ones, take `folder_path`, such as `Reports/2026`. With
  `create_parents=true` they create the folders that are missing.
- `POST /projects/{slug}/folders` takes `path` and `create_parents`.
- Moves, search, the folder tree, ZIP downloads, share links and direct shares also take
  paths.
- Share with a person by `email` or a team by `name`. Name project members by email, add
  team members by `email`, and give a team access by `project_slug`.
- The response to a new share link has its full `url`.
- `GET /auth/whoami` shows the account and the limits of the token in use.
- A resumable upload with `conflict_policy` `replace` no longer needs the ID of the file
  and its version. It finds the file by name.
- Send `null` to remove a project's storage quota or owner team. Administrators can also
  clear the quota on the website.
- Every response has an `X-Trace-ID` header that matches the server log.
- `expected_revision_id` on `POST /projects/{slug}/files` makes a replacement fail if
  someone else changed the file first. FileMonk ignored this field before.
- Files in project responses have their `path`.

## v0.8.0 - 2026-12-28

Administrators get a Status page that shows whether FileMonk works, how full it is and
who uses the space.

This release does not change the database, and no setting has to change. To go back to
v0.7.0, start the old version again on the same database. Nothing is lost.

### Added

- **Administration > Status** lists what needs attention: a database or storage location
  that does not answer, failing background jobs, missing or damaged files, lost audit
  entries, unsent email, and disks or storage limits that are more than 90% full. Each
  problem that has a page to fix it links there.
- The page also shows the memory and CPU of the server, the size of the database, what
  the files, old versions and trash take, the largest projects, the activity of the last
  7 days, and the five people whose files use the most space. It does not show what one
  person opened or downloaded.
- `GET /api/v1/admin/status` returns the same data to administrators. It answers 200 also
  when something is wrong, so read `health.healthy`.

### Changed

- The Administration link and `/admin` open Status instead of Users.

## v0.7.0 - 2026-12-28

AI agents such as ChatGPT, Claude, Claude Code and Codex can now work with files.

This release changes the database (migration 12). It only adds two tables, and no
setting has to change. Take a backup before you upgrade. Run the migration before the
new version starts, as the [upgrade guide](https://filemonk.mrkaran.dev/operations/upgrading/)
describes. Without it, the access tokens page and password resets fail.

To go back to v0.6.1 without losing data, start the old version on the same database
without migrating:

1. Remove `FILEMONK_FEATURES__ENABLE_MCP`, `FILEMONK_RATE_LIMIT__AGENT_CALLS` and
   `FILEMONK_RATE_LIMIT__AGENT_CALL_WINDOW` if you set them. v0.6.1 does not start with
   one. It ignores the same settings in the config file.
2. Set `database.auto_migrate` to `false`, and do not run `-migrate`. v0.6.1 stops with
   an error if it tries to migrate this database. `false` is the default, but
   `config.sample.huml` sets `true`.
3. Start v0.6.1. With the release Compose file, set the old image tag and run
   `docker compose up -d --no-deps api`, which skips its `migrate` service.

Agents cannot connect while v0.6.1 runs. Connected apps stay in the database and work
again after the next upgrade. A password reset on v0.6.1 does not disconnect them, so
disconnect them under **Account > Access tokens** after the upgrade if someone else may
have had the password.

Check these before you upgrade:

- Agent access is on by default. Existing access tokens also work at `/mcp`, with the
  access they already have. To turn off agents and app sign-in, set
  `features.enable_mcp` to `false`.
- `server.base_url` must be the address that people open. Apps cannot sign in while it
  is wrong.
- To let people connect apps by signing in, allow outgoing HTTPS from the server.
  FileMonk loads each app's description from the app's website. ChatGPT, and Claude on
  the web and desktop, must also be able to reach your FileMonk address from the
  internet.
- If a proxy passes on only some paths, add `/mcp`, `/oauth/` and `/.well-known/`.
- If you run the binary, install `poppler-utils` so that agents can read PDFs. The
  Docker image includes it.

### Added

- AI agents can find, read, write, move, share, trash and restore files at `/mcp`. They
  have the permissions and limits of the account they use, and the audit log shows what
  they did. There is a [guide](https://filemonk.mrkaran.dev/guides/agents/) in the docs.
- ChatGPT, Claude and Claude Code connect by signing in. People approve each app in the
  browser, choose read only or read and write, and can limit it to one project.
- **Account > Access tokens** lists connected apps and can disconnect them. The API has
  `GET /api/v1/connected-apps` and `DELETE /api/v1/connected-apps/{id}`.
- The dialog that shows a new access token has setup text for agents.
- The audit log records when an app is connected and disconnected. Entries for what an
  app did have its `connection_id`.
- `rate_limit.agent_calls` limits each access token or connected app to 120 agent calls
  in `rate_limit.agent_call_window`, which is one minute.

### Changed

- Resetting a password with an emailed link also disconnects the account's apps. Access
  tokens keep working.
- The `token_cleanup` job also removes expired app connections.

### Fixed

- A response that took longer than `server.read_timeout`, 30 seconds by default, could
  be cut off.
- Sharing answered 400 "invalid role" when the database failed. It now answers 500.

## v0.6.1 - 2026-12-27

This release does not change the database, and no setting has to change. To go
back to v0.6.0, start the old version again on the same database. Nothing is lost.

Check these before you upgrade:

- The `ttl_reaper` and `object_reaper` jobs, which empty old trash and free storage,
  now fail when they could not delete an entry. Before, they reported success. If
  the alert `FilemonkJobFailures` starts to fire, read the error under
  **Administration > Jobs** and fix its cause. For `object_reaper`, check that
  FileMonk can delete from the store and that every storage backend with files in it
  is still configured. Both jobs try again on their own. What they delete has not
  changed.
- Deleting a team now also ends its file and folder shares, with an audit entry for
  each.
- Each password sign-in now writes an audit entry.
- `-create-admin` now stops and changes nothing if it cannot write its audit entry.
- `GET /projects/{slug}/trash` without `limit` now returns up to 10,000 entries
  instead of 500, and answers 400 above that. Read a larger trash in pages with
  `limit` and `offset`.
- The docs said that the **Everyone** team holds all people. It holds the people who
  had an account when `-create-admin` last created one, and those whom an
  administrator added. Check its members if you use it to give access.
- A person or service account can now run 3 ZIP downloads at once, and a public link
  3 for each client address. Further ones get a 429 with `Retry-After` until one
  finishes. Scripts that download many ZIPs must wait and try again.

### Added

- The audit log records changes to names and quotas, password sign-ins, and what
  `-create-admin` does. An entry about one access token that was made with another
  one names both.
- Upload metrics count project, shared-folder and WebDAV uploads, with the new
  `protocol` values `multipart` and `webdav`.
- A limit on ZIP downloads at once, so that one person cannot slow the server down for
  everyone.

### Fixed

- Administrators who edit the same person, project, team or settings at once no
  longer undo each other's changes.
- Signing out ends the session even if it was just renewed, for example in another
  tab. The browser no longer says "Signed out" while a session is being renewed
  elsewhere.
- With several servers, people could be signed out when the clocks differed by more
  than a few seconds.
- The Trash page and API show every entry, in pages. They stopped at 500.
- "Keep both" no longer takes the name of another file in the same upload.
- The Move dialog and folder upload work in folders with more than 10,000 subfolders.
- A ZIP from a public link could hold two entries with one name, and unpacking kept
  only one of them.
- `-create-admin` no longer changes a password when the command fails.
- Uploads that failed late, or whose confirmation was lost, are counted, and
  `filemonk_active_uploads` no longer stays too high.
- The Job Executions panel in the Grafana dashboard separates failed runs from
  successful ones.

## v0.6.0 - 2026-12-27

This release changes the database (migrations 10 and 11). They only add tables
and one permission, and no setting has to change. Take a backup before you
upgrade.

To go back to v0.5.0 without losing data, start the old version on the same
database without migrating:

1. Remove any `FILEMONK_WEBHOOKS__*` environment variables. v0.5.0 does not start
   with one.
2. Leave `database.auto_migrate` off, which is the default, and do not run
   `-migrate`. v0.5.0 stops with an error if it tries to migrate this database.
3. Start v0.5.0. With the release Compose file, set the old image tag and run
   `docker compose up -d --no-deps api`, which skips its `migrate` service.

Webhooks and watched folders stay in the database and work again after the next
upgrade.

Check these before you upgrade:

- If the audit log cannot be written, these account changes now fail, and nothing
  is changed: finishing a password reset, changing a password, accepting an
  invitation, creating or revoking a token, deleting a person or service account,
  giving or taking away administrator rights, unlinking single sign-on, and saving
  the settings, the mail relay or a storage location. The first single sign-on
  that creates or links an account fails too. Other sign-ins, signing out and
  asking for a reset link keep working.
- A custom role that holds every project permission can no longer give someone the
  built-in **Admin** role until you add **Manage webhooks** to it.

### Added

- People can watch a folder, with or without its subfolders, and get an email when
  others add files. It goes out after ten quiet minutes, at most once an hour for
  each project, and never about their own uploads. The account page lists watched
  folders. This needs a mail relay.
- Signed webhooks tell another system when files and folders in a project change.
  They are off unless you set `webhooks.enabled`. Project admins add them on a new
  **Webhooks** page, which shows the deliveries of the last 30 days and can retry
  the failed ones. There is a guide in the docs.
- The audit log records deleted people, changes to administrator rights, and
  sign-outs. When a project gets another owning team, the entry names both.
- The docs explain how to stop a server that you start from a copy of the database
  from sending mail and webhooks.

### Changed

- Changes to people, passwords, tokens, service accounts, single sign-on links and
  settings are saved together with their audit entry. Either both are saved or
  neither is.

### Fixed

- Audit entries for the account changes above could be lost in a crash or under
  heavy load.
- A click beside the dialog that shows a new access token or invitation link closed
  it, and the token was lost.
- An error about a conflict was always titled "Already exists". It now shows the
  reason, for example that a folder no longer exists.

## v0.5.0 - 2026-12-26

This release does not change the database, and no setting has to change. To go
back to v0.4.0, start the old version again on the same database.

Check these before you upgrade:

- Scripts that read a folder with more than 10,000 entries in one API call must
  read it in pages with `limit` and `offset`. Such a call now gets a 400.
- With S3 storage, the credentials must be allowed to list the bucket
  (`s3:ListBucket`), or the `storage_reconciler` job fails. On AWS the server
  already needs this permission to start. Check it if your policy allows only
  some prefixes, or if you use another S3 store.
- If the audit log cannot be written, a change to files, projects, members,
  teams, roles or shares now fails, and nothing is changed. This includes
  removing a member and revoking a share.
- Scripts that filter the audit API by date must send a full time, such as
  `2026-01-31T00:00:00Z`. An invalid filter now gets a 400.

### Added

- The folder endpoints of the API take `limit` (up to 1,000) and `offset`. Each
  page has a `total` for the whole folder.
- The storage check lists the whole storage once a week and reports objects that
  the database does not know, for example after you restore an older backup. It
  never deletes them. Two servers that share a bucket report each other's
  objects. The alert rules in `deploy/prometheus/alerts.yml` have a new rule for
  this, `FilemonkUnknownObjects`.
- The audit log records who created, changed or deleted a team, who added or
  removed its members, and who changed its access to projects.
- The server logs a warning for each unknown key in the config file.

### Changed

- Folders with more than 200 entries open in pages of 200, sorted by the server.
  A folder with 20,000 files opened in half a second in our test, and in about
  two minutes before. Shared folders and public links have the same pages.
- The API answers 400 when a folder has more than 10,000 entries and the request
  has no `limit`, or when a project's folder tree has more than 10,000 folders.
  It never returns a shortened list. WebDAV and the web pages have no such limit.
- Changes to files, folders, uploads, the trash, projects, members, teams, roles,
  share links and grants are saved together with their audit entry. Either both
  are saved or neither is.
- An invalid `from`, `to` or `user_id` in the audit API gets a 400. It was
  ignored before, so the answer covered everything. The audit page and its CSV
  export refuse invalid dates too.
- Uploads in progress reserve space from the project's limit, not only from the
  person's. An upload that does not fit is usually refused before it is sent.

### Fixed

- Audit entries for the changes above could be lost in a crash or under heavy
  load. Entries for two changes at the same moment could be in the wrong order.
- Deleting a file or folder for good left its shares behind. A custom share role
  that only such shares used could not be deleted.
- A resumable upload that finished while the client asked for its status was
  reported as a conflict. It is now reported as finished.
- Some database errors during an upload were reported as "invalid folder" or
  "upload not found".
- A copy made over WebDAV on local storage was listed before it was safely on
  disk, so a crash could lose it.

## v0.4.0 - 2026-12-25

This release changes the database (migrations 8 and 9). Take a backup before
you upgrade: it is the only way back to v0.3.0. An older server cannot open
public links after migration 8, and rolling that migration back revokes every
link.

Check these before you upgrade:

- Scripts that revoke a public link must send its `id`, not its token. The list
  of links no longer contains tokens.
- The share dialog shows a link's address only when you create it. Links that
  exist keep working.
- Migration 9 blocks sign-ins for a moment while it builds an index.
- A damaged file can now go unnoticed for about 7 days, because FileMonk no
  longer checks every file several times a day. **Run now** on the storage
  check still checks everything.

### Changed

- A public link's address is shown only when you create the link. The share
  dialog lists older links without it, and you can still revoke them.
- `GET /api/v1/projects/{slug}/share-links` no longer returns `token`, and
  `DELETE /api/v1/projects/{slug}/share-links/{id}` takes the link's `id`
  instead of its token.
- The same list accepts `resource_type` and `resource_id` to return the links
  for one file or folder. A request with only one of them, or with an invalid
  value, gets a 400. Both were ignored before.
- The API answers 400 to some requests that scripts may send:
    - a `max_downloads` below 1 for a new public link;
    - an empty name, or one made only of spaces, for a project, team, service
      account or person. A stored name sent back unchanged is still accepted;
    - an `offset` below 0 or above 2147483647. These failed with a 500 before.
- Scheduled checksum passes wait 7 days after a complete one, so a small
  instance no longer reads every file about 8 times a day. A pass that could not
  read a file does not wait.
- A project folder uploads up to three small files at a time.
- A ZIP download reads small S3 files up to four at a time. Each download can
  use up to 32 MiB more memory.
- Pages and API responses are compressed. `filemonk_http_response_size_bytes`
  and the sizes in the request log now count the compressed bytes, so expect
  both to drop.
- Downloads that FileMonk streams from S3 use one request for the whole file.
  A 100 MiB file took 14 requests and read 200 MiB from the bucket.
- The teams page shows five members for each team and the number of others. A
  team's own page still lists everyone.
- The hourly cleanup deletes sign-in tokens 7 days after they expire. It kept
  them for as long as the person stayed signed in, and one cleanup could take
  many seconds. Reusing a token that old no longer signs the person out
  everywhere.
- Repeat page views no longer download scripts and icons again. Searches on
  **Administration > Projects**, the Move dialog, uploads, and share pages send
  fewer requests or queries.
- For contributors: `just test-e2e-frontend` builds the server, starts it on its
  own database, and runs the browser tests.

### Security

- The database stores a SHA-256 hash of each public link's token instead of the
  token, so a leaked database or backup does not open the links. Backups made
  before the upgrade still contain the tokens. Revoke and replace the links if
  one of those may have leaked.
- Error logs hide the token in a public link's path, as the request log already
  did.

### Fixed

- A server error or a lost connection while the browser renewed its session was
  shown as "Signed out" and stopped uploads. The page now says to try again.
- `POST /api/v1/auth/refresh` used up the refresh token when the database failed.
  It now answers 500, and the same token works on the next try.
- Replicas whose clocks differ by up to 30 seconds accept each other's new
  sign-ins.
- With an uppercase scheme in `server.base_url`, such as `HTTPS://`, the cookie
  that unlocks a password-protected link was sent without its `Secure` flag.
- An upload stayed at "Uploading" when the server's error had no content type.
- Failed uploads through public links, and resumable uploads that could not be
  stored, were missing from the upload failure metric. Its alert may fire more
  often.
- Adding a file just as another with the same name finished uploading could fail
  with "already exists". It now keeps both.
- Files uploaded to a shared folder or a public link without a content type are
  stored as `application/octet-stream`.
- Deleting a large selection sent every request at once. It now deletes one item
  at a time.
- Restoring or deleting several items in the trash now says how many failed and
  why.
- Restoring a folder together with items deleted earlier from inside it puts
  those items back in the folder.
- **Empty trash** empties a trash of more than 500 items. It deleted only the 500
  on the page.
- Saving a team's limits, a project's storage, or the file settings no longer
  changes a size that nobody edited. Sizes were rounded to two decimals, and a
  team's maximum file size of 5 MiB or less was removed. The forms now have a
  unit menu.
- A database error on a public link or a share list was reported as "not found".
- The System page shows `features.metrics_addr`.

## v0.3.0 - 2026-12-24

This release changes the database (migration 7). Take a backup before you
upgrade. If a mail relay is configured, the new optional emails start on for
everyone.

### Added

- Email when somebody adds you to a project, shares a file or folder with you,
  or sends files to your file drop, when your access token expires within
  7 days, and when a project you administer reaches 90% of its storage. Each
  person can turn these off under **Account**.
- Email when your password changes.
- `just mail-preview DIR` writes HTML and plain-text samples for every email.
- Instance administrators can issue, list, and revoke individual service
  account tokens under **Administration > Service accounts**. The form
  defaults to read-only access for 90 days and requires a project choice.
- `GET /api/v1/service-accounts/{id}/tokens` lists token metadata.
  `DELETE /api/v1/service-accounts/{id}/tokens/{tokenID}` revokes one token.
- The audit log records service account creation, renaming, and deletion,
  and token issuance and revocation. File operations over REST, resumable
  uploads, and WebDAV include the calling token's ID.

### Changed

- Email now includes HTML and plain text, a specific subject, the public
  site name and a reason for delivery. FileMonk sets a unique Message-ID
  and greets the mail relay with the public hostname.
- Updated the Go modules, UI packages, build tools, and the SeaweedFS and AWS
  CLI images in the Compose files.
- The project page puts the file list first. Search and filters sit in one row
  on top of the list, uploads are one button with a menu, and members, project
  settings, the audit log, and trash are in the project menu (**⋮**).
- Uploading a name that is taken now asks once what to do: replace, keep both,
  or skip. The page checks the folder as it is at that moment. The **On
  conflict** control and the per-file choices are gone.
- The project page shows how long new files are kept, and **Upload with an
  expiry** sets a different time for one batch.
- Search filters offer choices for file type, size, and uploader in place of
  free text, and each active filter can be removed on its own.
- Every page and dialog has a cleaner layout and shorter text. Settings group
  each topic beside its fields, tables show fewer columns, and pages work on a
  phone.
- Groups are called teams everywhere in the web interface. The API keeps
  `groups`.
- Inviting somebody shows a link to send in place of a bare token.
- Audit log labels and background jobs are in plain words, such as "Deleted
  file for good" and "Frees storage from deleted files". Action names in the
  API and in exports are unchanged.

### Security

- markdown-it 15.2.1 for Markdown previews. It fixes inputs that made parsing
  very slow.

### Fixed

- The ZIP preview showed each file in a very tall row.
- A share link downloaded once says "1 download" instead of "1 downloads".
- Expired access tokens now show **Expired** and have no revoke action.
- WebDAV could hide an edit or let a stale save overwrite it when two versions
  had the same size and timestamp. File ETags now identify the revision.
- A slow WebDAV upload or copy could overwrite a file after someone moved it
  or renamed its parent. FileMonk now rejects the write if the target changed.
- WebDAV now checks HTTP and DAV conditions before changing files. Ignoring
  those conditions could replace, move, or delete a newer edit.
- WebDAV now honors property selections, reports read-only properties,
  rejects invalid request bodies and paths, and returns matching GET and HEAD
  headers. The obsolete, incorrectly encoded `Digest` header has been removed.

## v0.2.0 - 2026-12-24

### Added

- `server.additional_base_urls` lets one instance answer on several hostnames.
  SSO, browser requests, and WebDAV moves work on each.
- Administrator approval for self-registered SSO accounts, and a separate list
  of domains that can sign up. Both are in **Administration > Settings >
  Accounts**.
- **Administration > Users** has a tab for each account status, shows and edits
  each user's groups, and approves several sign-ups at once.
- `POST /users/approve`, `PUT /users/{id}/groups`, and `status` and `type`
  filters on `GET /users`.

### Deployment

- Rolling back migration `000006_signup_approval` leaves people who are waiting
  for approval deactivated.

### Security

- Go 1.27.5 for builds and the release image. It fixes six vulnerabilities in
  the Go standard library that FileMonk could reach: GO-2026-7037, GO-2026-7038,
  GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052.

## v0.1.4 - 2026-12-09

### Added

- Optional storage quotas per user and a default quota for regular projects.
  Administrators can override a user's quota and personal workspace quota.
- Project default file lifetimes and a separate maximum lifetime for personal
  workspaces.

### Changed

- `POST /projects` returns HTTP 403 when a non-admin supplies `storage_quota_bytes`.

## v0.1.3 - 2026-12-09

### Added

- Optional **My files** workspaces for human accounts, with private browsing,
  per-workspace storage limits, sharing, and retention-aware offboarding.

- Instance-wide maximum file TTL in **Administration > Settings > Files**,
  with a per-project preview and an audited job to apply the cap to existing
  files.

### Changed

- Administrator re-invites for joined accounts now send the reset link by email only.

### Deployment

- Migration `000004_personal_workspaces` makes the upgrade one-way once a
  personal workspace has been created or while any account is deactivated.
  Restore a pre-upgrade backup to return to an earlier release.

## v0.1.2 - 2026-11-30

### Added

- `just dex` starts Dex, a local OIDC provider with test accounts, for trying
  SSO sign-in during development. See "Testing SSO locally" in CONTRIBUTING.md.

- OIDC protocol hardening: PKCE (`S256`) and `nonce` on every flow, a single
  `__Host-fm_oidc` / `fm_oidc` flow cookie, UserInfo fallback when the ID token
  omits `email`, a 10-second outbound HTTP timeout, and per-provider
  `display_name` and `scopes` configuration with startup validation.
- SSO audit events (`user.oidc.login`, `user.oidc.link`, `user.oidc.denied`,
  `user.oidc.unlink`), SSO rate limiting and metrics, safe `next` redirect
  preservation, and fixed error messages on `/login` via `sso_error`.
- Server-rendered SSO buttons on `/login` for configured OIDC providers and
  `display_name` in `GET /api/v1/auth/providers`.
- Admin action to unlink an account's SSO identity (`DELETE /api/v1/users/{id}/identity`
  and **Unlink SSO identity** in Admin → Users).
- `password_login_enabled` runtime setting in Admin → Settings → Accounts to
  disable password sign-in when OIDC is configured and an administrator has a
  linked identity.
- Authentication guide (`docs/content/features/authentication.md`) with an
  end-to-end Zitadel walkthrough.

### Changed

- OIDC identities are now bound to `(oidc_issuer, oidc_subject)` via migration
  `000002_oidc_issuer`; pre-existing bindings are upgraded on next sign-in.
- First SSO sign-in on an invited account expires its outstanding invitation
  tokens in the same transaction.
- SSO sign-in now requires a verified email address and checks the email domain
  allowlist on every sign-in; self-registration creates no account while the
  allowlist is empty; callback failures redirect `303` to `/login?sso_error=<code>`.

### Fixed

- Settings switches render their saved state on first paint instead of
  animating from off to on once the page script loads.

- Opening a project as a member whose role grants the audit log but not the
  files now goes to the audit log instead of a 403. This covers the sidebar,
  the project list and the Open menu.
- `FILEMONK_SERVER__TRUSTED_PROXIES` as documented (a JSON array) was read as
  one invalid entry, so no proxy was trusted. List-valued environment variables
  now accept a JSON array or comma-separated values.
- Startup refuses a `server.trusted_proxies` entry that is not a CIDR block,
  instead of silently ignoring it.
- `just dev-docker` waits for the stack and seeds the browser-test account
  inside the server image, so it needs only Docker and `just`.

### Changed

- Go 1.27.4 for builds and the release image, on Alpine 3.24.
- Dependency updates: pgx 5.13.0, chi 5.5.0, golang-migrate 4.20.1, AWS SDK
  for Go v2 (S3 1.117.0), golang.org/x/crypto 0.59.0, x/oauth2 0.38.0,
  x/sync 0.25.0, tint 1.2.1, Alpine.js 3.17.5, aws-cli 2.42.6 in Compose, and
  zensical 0.1.4 for the docs, which now needs Python 3.11 or newer.

## v0.1.1 - 2026-11-29

### Added

- `features.metrics_addr` serves `/metrics` on a separate listener, such as
  `127.0.0.1:9100`. When it is set, the public server no longer answers
  `/metrics`. Leaving it empty keeps the old behaviour.

### Fixed

- The project audit page no longer links its breadcrumb to the project for a
  member whose role grants the audit log but not the files, which led to a 403.

### Changed

- Oat 1.1.0. Buttons use the app font, and `title` tooltips render as
  popovers on hover. The mobile folder toolbar keeps two rows.
- Dependency updates: AWS SDK for Go v2 1.48.0 (S3 1.116.0), koanf 2.4.1,
  VictoriaMetrics/metrics 1.45.0, markdown-it 15.0.3, papaparse 5.7.1,
  Playwright 1.65.1, and current pinned GitHub Actions.

## v0.1.0 - 2026-11-28

First public release. Expect breaking changes before 1.0, including in the
database schema.

### Added

- **Single Go binary and PostgreSQL.** `filemonk-server` runs the REST API
  (`/api/v1`), WebDAV (`/dav/{slug}/`), TUS resumable uploads
  (`/api/v1/projects/{slug}/upload`), server-rendered HTML pages with Alpine.js
  and Oat CSS (`/`), and six in-process background jobs coordinated by
  PostgreSQL leases. Configure the server with an optional HUML file
  (`-config`) and `FILEMONK_*` environment variables using `__` between nesting
  levels. Startup exits on unrecognized `FILEMONK_*` variables. CLI flags
  include `-migrate` (applies embedded migrations and exits), `-create-admin`
  (reads the password from `FILEMONK_ADMIN_PASSWORD`), and `-version`.
- **Storage backends and runtime configuration.** Store files on an
  S3-compatible store (AWS S3, SeaweedFS, MinIO, Cloudflare R2, or Backblaze
  B2) or the local filesystem, selected instance-wide by
  `storage.default_backend`. S3 downloads redirect to two-minute presigned URLs
  unless streamed for a password-protected share, a download-limited share, or
  an inline PDF preview. Local downloads stream through FileMonk. Each backend
  type has one active storage location, seeded from bootstrap configuration on
  first boot and managed in the admin UI afterward. Runtime settings and
  storage locations refresh from PostgreSQL every five seconds across replicas,
  and SMTP settings refresh on next use after a five-second cache TTL.
- **Projects, folders, files, search, and ZIP downloads.** Manage nested
  folders that share one namespace with files inside each parent folder,
  rename, single and bulk move, trash and restore, folder uploads (**Upload
  folder** and drag-and-drop directory traversal), and streaming ZIP downloads
  for folders or up to 200 selected items
  (`GET /api/v1/projects/{slug}/download-zip` and
  `GET /api/v1/shared/download-zip`, capped at 10,000 entries, 10 GiB
  uncompressed, and a 10-second preparation deadline). Project search filters
  by name, MIME type, uploader (`GET /api/v1/projects/{slug}/search/uploaders`),
  modified date, size, and entry type before pagination and keeps active
  filters in the URL. Long lists paginate on the server, while in-page tables
  sort by column and filter as you type.
- **File previews.** Preview `application/pdf` files inline inside a sandboxed
  same-origin frame (`?preview=1`), view CSV and TSV files as sortable tables,
  render Markdown with raw HTML disabled and no automatic image requests,
  inspect collapsible JSON with original numeric precision and duplicate keys,
  and browse or download individual entries from ZIP archives through range
  requests without extracting to disk.
- **Resumable TUS and single-request uploads.** TUS 1.0.0 uploads stage
  immutable blocks in the configured storage backend with five-minute upload
  leases, offset compare-and-swap, persisted SHA-256 hash state across resumes,
  background finalization, seven-day completion receipts, and browser reload
  recovery that verifies a reselected file byte for byte. Upload conflict
  policies support `error`, `skip`, `keep_both`, and `replace` with a batch
  default and per-file overrides. Single-request multipart uploads are
  available at `POST /api/v1/projects/{slug}/files`, shared folders, and public
  drop links. Administrators can restrict uploads to an instance-wide filename
  extension allowlist (`allowed_file_extensions`).
- **File version history.** Replacing a file through upload, version restore,
  or WebDAV `PUT`, `COPY`, or `MOVE` keeps the previous content as an immutable
  version under the same file ID. Version history lists uploader, timestamp,
  size, and SHA-256 checksum with download and restore actions. Stale
  replacements fail against `expected_revision_id` with HTTP 409.
  `file_version_limit` defaults to 10 versions per file including the current
  version (range 1 to 100), and retained versions of live files count toward
  project quota.
- **Public share links and directed share grants.** Public share links
  (`/s/{token}`, 32-byte random base64url token) share a file or folder tree
  with an optional bcrypt password, expiry date, download limit, or write-only
  file-drop mode (`allow_upload`). Unlocking a password-protected link sets a
  15-minute signed `HttpOnly` `fm_share_unlock` cookie so browsers stream
  downloads to disk. Share grants give named users or teams `viewer`,
  `uploader`, `editor`, or custom share roles on a file or cascading folder
  subtree under `/shared` with no public URL. Both forms revoke immediately and
  follow instance-wide sharing switches.
- **Role-based access control and teams.** Built-in project roles (`viewer`,
  `editor`, `admin`), built-in share roles (`viewer`, `uploader`, `editor`),
  and custom project and share roles managed under **Administration > Roles**.
  Teams own projects, grant project access, and define storage quotas,
  file-size ceilings, and retention defaults. When multiple teams apply to a
  project, the most restrictive limit wins. Demoting or deleting the last
  active instance administrator returns HTTP 409.
- **Deletion lifecycle and data integrity.** Per-file, per-folder, team, or
  instance TTLs move expired files to a recoverable trash
  (`trash_retention_days`, default 30 days). Purged files and pruned versions
  enter `pending_object_deletions` for a two-hour grace period before
  `object_reaper` deletes storage bytes, keeping sequential database dumps and
  object copies consistent. `storage_reconciler` runs every 30 minutes to
  report missing objects, stalled uploads, and sampled SHA-256 checksum
  mismatches without modifying stored data.
- **Accounts, authentication, and scoped tokens.** Local password sign-in,
  optional OIDC sign-in, single-use invitation links (seven-day expiry),
  optional SMTP password-reset links (45-minute expiry) delivered in the URL
  fragment, and an email domain allowlist. Users can change a local password on
  `/account` (`PUT /api/v1/users/me/password`), ending other sessions and
  invalidating prior JWT access tokens immediately via `password_version`.
  Personal access tokens (`fm_pat_` prefix) support `read_only` (default
  `true`), optional single-project binding (`project_slug`), and explicit
  `admin` scope, alongside service accounts for automation. Browser sessions
  use `HttpOnly` cookies (`fm_session` and `fm_refresh`) with in-place renewal
  for safe navigations and `POST /api/v1/auth/session` rotation for API calls
  and uploads.
- **REST API, OpenAPI, and WebDAV.** Full JSON API under `/api/v1` backed by a
  checked-in OpenAPI 3.1 contract (`openapi.yaml`). Class-1 WebDAV mount per
  project at `/dav/{slug}/` using HTTP Basic authentication with account email
  and a personal access token.
- **Audit logging and administration UI.** Project audit log
  (`/p/{slug}/audit` and `GET /api/v1/projects/{slug}/audit`) and instance
  audit log (`/admin/audit`, with CSV export) record actor, action, IP address,
  and user agent for every file and administrative operation. WebDAV actions
  use the same names as the REST API with `metadata.via` set to `webdav`. Admin
  settings span six pages: Files, Sharing, Accounts, Storage, Mail, and System.
- **Operations, backups, and release artifacts.** Health endpoints (`/health`,
  `/health/live`, `/health/ready`), Prometheus metrics (`/metrics`, including
  both S3 and local storage metrics), shipped alert rules
  (`deploy/prometheus/alerts.yml`), and a Grafana dashboard
  (`deploy/grafana/filemonk-dashboard.json`). Incremental hard-linked snapshot
  backups (`scripts/backup.sh`), an end-to-end restore drill
  (`scripts/restore-drill.sh`), systemd timer units (`deploy/systemd/`),
  standalone `deploy/docker-compose.yml`, multi-arch container images at
  `ghcr.io/mr-karan/filemonk` (`linux/amd64` and `linux/arm64`), and GoReleaser
  binaries with checksums for Linux and macOS.

### Security

- **CSRF and framing protection.** Unsafe cookie-authenticated requests and
  `/login` require same-origin evidence (`Origin`, `Referer`, or
  `Sec-Fetch-Site: same-origin`) matching `server.base_url`. Every response
  sends `X-Frame-Options: DENY` and a baseline `Content-Security-Policy`
  (`object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'`),
  relaxing framing only for sandboxed same-origin PDF previews.
- **Credential sealing and access boundaries.** Stored storage credentials and
  SMTP passwords are encrypted with AES-256-GCM under `settings.encryption_key`
  (with `settings.previous_encryption_key` for key rotation) and bound to their
  destination metadata. Personal access tokens cannot change passwords or
  manage tokens.
- **Anonymous endpoint rate limiting.** Configurable limits protect failed
  sign-ins (10 per 5 minutes per IP), password reset requests (10 per 5 minutes
  per IP and 3 per 15 minutes per account), share-link password attempts (5 per
  minute per token), and public file drops (30 per 10 minutes per link and per
  IP).

### Known limitations

- Single-tenant by design. One install serves one organization. There is no
  `organizations` table and there will not be one.
- Logging out revokes the refresh token, while the current JWT access token
  stays valid until expiry (15 minutes by default). Changing or resetting a
  password invalidates prior access tokens immediately.
- `features.enable_registration` defaults to `false`. Turning on OIDC does not
  open self-registration by itself.
- `server.trusted_proxies` must list your reverse proxy. Authentication and
  public share rate limits key on client address, so an empty list behind a
  proxy puts all callers in one bucket. Built-in rate limiters are stored in
  process memory per replica.
- FileMonk does not terminate TLS. Run it behind a reverse proxy.
- WebDAV `LOCK` and `UNLOCK` return `501 Not Implemented`.
- Storage location identity fields freeze once a location holds files or active
  uploads, and FileMonk does not migrate objects between storage backends.
