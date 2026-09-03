---
title: Roles & teams
---

# Roles & teams

Who may do what inside a project, and how access scales past one project
without adding people one at a time.

Two vocabularies are involved and they are easy to blur. **Roles** answer
"what may this person do here". **Teams** answer "who is this person, and what
does that carry with it": membership, limits, and a way to reach projects
nobody added them to individually. The rules live in middleware and in SQL,
not in handler code, which is why they hold across the API, WebDAV, and the
web UI without three copies to keep in step.

---

## 1. The roles

Four tiers exist. Three of them can be held as project membership; the fourth
exists only on a share grant. The matrix below is exactly what
`model.GetPermissions` returns; there is no other definition.

| Capability | viewer | uploader | editor | admin |
|---|:-:|:-:|:-:|:-:|
| View files, folders, project | ✓ | ✓ | ✓ | ✓ |
| Download | ✓ | ✓ | ✓ | ✓ |
| Upload | | ✓ | ✓ | ✓ |
| Create folders | | ✓ | ✓ | ✓ |
| Rename | | | ✓ | ✓ |
| Delete (files, folders) | | | ✓ | ✓ |
| Edit file metadata | | | ✓ | ✓ |
| Create share grants and links | | | ✓ | ✓ |
| Manage members | | | | ✓ |
| View audit log | | | | ✓ |
| Delete the project | | | | ✓ |
| Purge from trash | | | | ✓ |

### `uploader` is a grant tier, not a membership tier

The role exists so a team can hand another team a **drop-box folder**: add to
it, read from it, but never make an existing file disappear. No delete and no
rename, since either one lets the holder remove something its owner left
there. That is a coherent thing to say about one folder. Across a whole
project it is not a level anyone has asked for, so the API keeps the two
vocabularies apart with separate allowlists:

- `POST /api/v1/projects/{slug}/members` accepts `viewer`, `editor`, `admin`.
  Sending `uploader` returns `400 invalid role`.
- `POST /api/v1/projects/{slug}/shares` accepts `viewer`, `uploader`,
  `editor`. Sending `admin` returns `400 invalid role`: a grant delegates one
  file or folder, and the admin tier is about the project: members, deletion,
  audit. Nothing a grant covers could use it.

Team access rows (`POST /api/v1/groups/{id}/projects`) use the membership
allowlist, defaulting to `editor`. Share grants default to `viewer`.

!!! warning
    The database enum `user_role` contains all four values, and the validation
    above lives in the handlers. A hand-written `INSERT INTO project_members
    ... VALUES (..., 'uploader')` will be stored, not rejected. Only the API
    enforces the context rules; do not "fix" a role by editing rows.

Share grants and links themselves are covered in [Sharing](sharing.md); the
part that matters here is that a grant confers **no project role at all**. An
editor grant on one folder does not open the project, its other folders, its
member list, or its audit log. A test in `internal/e2e/ownership_test.go`
exists purely to keep it that way.

---

## 2. Where the checks run

In middleware, not in handlers. Two pieces do all of it:

- **`LoadProject`** resolves the `{slug}` URL param to a project, then the
  caller's role in it, and puts both into the request context. Unknown slug is
  404, no session is 401, no role is 403.
- **`RequirePermission(...)`** wraps a route group and checks one capability
  from the role in context.

The role itself is resolved by `middleware.EffectiveProjectRole`: the stronger
of the caller's own membership row and the roles their teams hold, plus one
policy on top, covered in the next section.

The gates, as wired in `cmd/server/main.go`:

| Route group under `/api/v1/projects/{slug}` | Gate |
|---|---|
| `GET /` (project), `GET /folders`, `GET /files/{id}`, search, member list | any access |
| `PATCH /` (name, description) | upload |
| `POST /upload/…`, share-link and grant management | upload / create-shares |
| Create folders, upload files | upload |
| Rename, delete, restore from trash | rename / delete |
| `DELETE /` (project), purge from trash, audit log | delete-project / view-audit |
| Add, change, remove members | manage-members |

Three surfaces, one rulebook:

- **WebDAV** (`/dav/{slug}`) runs the same `LoadProject` middleware, so a
  mounted drive and the browser cannot disagree about who may write.
- **The server-rendered pages** resolve the role through the same
  `EffectiveProjectRole` call and hand templates a `Perms` set derived from
  `GetPermissions`. Templates only decide whether a control is *drawn*; the
  enforcement is the API behind it.
- **`/api/v1/shared/*`** is the deliberate exception: a grantee is by
  definition not a project member and never passes through `LoadProject`, so
  each handler there authorizes from the grant alone: a grant on the file
  itself, or on any folder at or above it, strongest wins, scoped to the
  project the file actually lives in.

---

## 3. Instance admin and project admin

Two different things that share a word:

| | Project admin | Instance admin |
|---|---|---|
| What it is | A membership role in one project | A flag on the account (`user.is_admin`) |
| Who sets it | A project admin | Another instance admin, or `-create-admin` |
| Reaches | That project | Every project, plus users, teams, settings |

An instance administrator is an administrator of every project, **but only
where they hold no membership of their own**. An admin who was also added to a
project as `viewer` stays a viewer there, deliberately, so the audit log
records what the project says about them rather than flattening every admin
visit to `admin`.

Beyond the whole admin surface (user and team management, service accounts,
jobs, settings, the `/admin` pages), two checks that look like project powers
are instance-admin only: changing a project's `storage_quota_bytes` or
`owner_group_id` (and its storage backend). The reason is the same one as the
limit rule below: both are ways *out* of a team's quota, and the people a
quota constrains are exactly the people who would use them.

The project owner is always admin: creation writes an admin membership row for
the creator, and the member endpoints refuse to add, re-role, or remove the
account named as owner (`409` / `400` responses, not silent behavior).

---

## 4. Teams

A team is a group of accounts that can be addressed as a unit, can own
projects, and carries limits its projects inherit. Creating teams, editing
their membership, and setting their limits are instance-admin actions; any
authenticated user can list teams and their members (the share dialog needs
that).

Two separate relationships between a team and a project:

- **Ownership** (`owner_group_id`): exactly one team, the one accountable for
  the project and the source of its limits. A team that still owns anything
  cannot be deleted; the API answers `409 group still owns projects` until
  the projects are transferred. This is a decision someone must make, not a
  side effect of deleting a team.
- **Access** (`team_project_access`): any number of teams, each with a role
  (`viewer` / `editor` / `admin`, default `editor`). Losing access is not
  losing the project, so deleting a team with only access rows is fine; the
  rows cascade away.

!!! note
    Ownership confers **no role** by itself. A team can own a project and be
    unable to open it. Access rows are what let people in.

A member of a team can reach every project the team has access to, without a
membership row of their own. The project shows up in their listing, and they
act with the role the team confers. Where a person reaches a project both
ways, **the strongest role wins**: a direct `viewer` who sits in an
`editor` team is an editor; an `admin` member inside a `viewer` team is not
demoted.

---

## 5. Team limits

Each team carries three optional limits:

| Field | Binds |
|---|---|
| `storage_quota_bytes` | Total live bytes across the project |
| `max_file_size_bytes` | One upload, on every write surface |
| `default_ttl_days` | How long new files stay live (then trash) |

A limit that is unset (`NULL`) means the team **declines to decide**, not
"unlimited". It neither raises nor lowers the answer, and the next tier
speaks.

Where a project is reachable through several teams (its owner plus everything
granted access), the **most restrictive** value of each limit applies. This
was the correction to the first draft, and the reason is the whole rule:
resolved most-permissively, every limit is escapable, since anyone told they
are over quota need only be added to a second group. A user who genuinely
needs more asks for the limit to be raised, which is a conversation.

Resolution, most specific first:

```text
project's own storage_quota_bytes override   (instance-admin only to set)
  → its teams, most restrictive where they disagree
    → instance settings (/admin/settings)
      → built-in defaults
```

Only the quota has a project-level override. File size and TTL come from teams
or the instance (plus a per-folder TTL default for expiry, see
[Storage & retention](storage.md) for the full ladder).

The number a page shows is a read for display. The quota an insert is actually
held to is resolved a second time **inside the insert's transaction, under the
project's row lock** (`CreateFileWithinQuota`), so concurrent writers cannot
each approve against a stale total. Team quotas are enforced on every write
surface: API, WebDAV, and uploads through a share grant, where the bytes
count against the project's quota and the file is attributed to the grantee.

---

## 6. The Everyone group

Every instance has a team named **Everyone**, and it is worth knowing what it
is and is not:

- **Who is in it**: every human account. It is created automatically, by
  migration when accounts already exist, or by the first `-create-admin` run
  on a fresh database (a fresh install has no accounts to attribute the group
  to, so the first administrator creates it).
- **Service accounts are excluded, deliberately.** "Everybody with an account
  on this instance" describes people; a service account is a credential a
  person made for a script, and putting it in the default team would silently
  grant that script whatever the team is granted, for as long as it exists.
  Access for a bot should be something someone decided: add it to a project
  or a real team by hand.
- **What it grants: nothing, by itself.** It owns no projects and sets no
  limits. A quota nobody asked for looks like a bug to whoever hits it first.

Its value is as an address: grant Everyone `viewer` access to a project, or
share a folder to it, and every human account gets that access in one action.
It is otherwise an ordinary group; no code path special-cases it. Re-running
`-create-admin` tops up membership (adds accounts not yet in it) but never
*replaces* it, so an administrator who deliberately removed someone does not
get them back. It can even be deleted, subject to the same `409` as any team
that still owns projects.

---

## 7. Managing members

Project admins (and instance admins, in any project) manage membership:

```bash
# Add — by email, with a membership role
curl -X POST https://files.example.com/api/v1/projects/marketing/members \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"email": "dev@example.com", "role": "editor"}'

# Change a role
curl -X PATCH https://files.example.com/api/v1/projects/marketing/members/<user-uuid> \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"role": "viewer"}'

# Remove
curl -X DELETE https://files.example.com/api/v1/projects/marketing/members/<user-uuid> \
  -H "Authorization: Bearer $TOKEN"
```

The rules the handler adds on top of the `manage-members` gate:

- The owner cannot be added (they are already admin), re-rolled, or removed.
- You cannot remove yourself; there is no self-service leave endpoint.
- Adding an existing member is a `409`, not a silent role change.

Every change lands in the audit log: `member.add`, `member.update`,
`member.remove`, visible to project admins at
`GET /api/v1/projects/{slug}/audit` and in the admin audit view. Personal
access tokens and service accounts authenticate as accounts and hold roles
exactly like a person; nothing about them changes the matrix above, and
service accounts reach nothing until someone grants it.
