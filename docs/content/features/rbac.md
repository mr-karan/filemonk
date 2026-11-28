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

## 1. Roles and permissions

A role is a reusable named set of typed permissions, not a hard-coded level.
The built-in project roles are `viewer`, `editor`, and `admin`. The built-in
share roles are `viewer`, `uploader`, and `editor`. Instance administrators
can create custom roles under **Administration > Roles**.

Project permissions independently cover project metadata, members, folder
creation/rename/move/retention/deletion, file read/download/upload/rename/move/
metadata/deletion, sharing, audit, and trash. Share roles contain only actions
implemented by the shared-resource API: `folder.read`, `folder.create`,
`folder.rename`, `folder.delete`, `file.read`, `file.download`, `file.upload`,
`file.rename`, and `file.delete`. Move, retention, metadata, audit, and trash
are project-scope only, so no share role can hold them. A project role must
include `project.read`, because every project route establishes that boundary
first.

`folder.delete` at share scope stops at the granted folder itself, and at any
folder that contains one. That check lives in the shared handler, not in the
role: whether a folder is the root of a grant depends on who is asking, so it
is not a property of a permission.

Both shared folder mutations re-evaluate authorization **inside the
transaction that writes**, through `Evaluator.FolderMutationCheck`, against
the tree as it stands under that transaction's lock. A share grant's authority
depends on where a folder sits, so a decision made when the request arrived
can be stale by the time the write lands. Project membership does not depend
on position, so the project routes decide once and do not re-check.
[Sharing](sharing.md) covers the reasoning.

`rbac_roles`, `rbac_permissions`, `rbac_permission_scopes`, and
`rbac_role_permissions` are authoritative. Membership, team access, and share
grants reference a role by `role_id`, queried through the
`user_project_bindings` and `user_grant_bindings` views. Database triggers
reject cross-scope assignments. Migration `000038` dropped the legacy `role`
enum column and its sync trigger.

### The built-in uploader

The share-scoped uploader is a drop-box role: it can read and add files and
folders, but cannot rename or delete files. It is not a project role. Custom
roles replace the old need to squeeze every policy into four enum values.

Role assignment accepts either `role_id` or a built-in slug during the
compatibility period. New clients use `role_id`.

Share grants and links themselves are covered in [Sharing](sharing.md). The
part that matters here is that a grant confers **no project role at all**. An
editor grant on one folder does not open the project, its other folders, its
member list, or its audit log. A test in `internal/e2e/ownership_test.go`
exists purely to keep it that way.

---

## 2. Where the checks run

`authorization.Evaluator` is the single policy engine. `LoadProject` requires
`project.read`, then `RequireAction(...)` gates each project route with a typed
operation. Resource-aware WebDAV and shared handlers evaluate the loaded file
or folder against the same engine.

Effective permissions are the union of project ownership, direct membership,
every matching team role, exact resource grants, and inherited grants on
ancestor folders. Role rank is presentation metadata only. It never grants
authority.

The gates, as wired in `internal/app/app.go`:

| Route group under `/api/v1/projects/{slug}` | Gate |
|---|---|
| `GET /`, folders, files, search, member list | `project.read` plus the relevant read action |
| `PATCH /` (name, description) | `project.update` |
| Create folders, upload files | `folder.create` / `file.upload` |
| Rename, move, metadata, retention | one field-specific action for each operation |
| Delete and restore from trash | resource delete / `trash.restore` |
| `DELETE /`, purge, audit | `project.delete` / `trash.purge` / `audit.read` |
| Add, change, remove members | `member.manage` |
| Share grants and public links | `share.manage` |

Three surfaces, one rulebook:

- **WebDAV** maps each method to the same typed actions used by the JSON API.
- **Server-rendered pages** project persisted permission codes into capability
  flags. Templates hide unavailable controls, while the API enforces again.
- **`/api/v1/shared/*`** resolves exact and inherited grants for the requested
  resource. Instance administrators on shared routes follow their grants.

When assigning a role, every permission in the target role must also be in the
caller's effective project permissions. This closes privilege escalation via
a newly created membership or share grant.

---

## 3. Instance admin and project admin

Two different things that share a word:

| | Project admin | Instance admin |
|---|---|---|
| What it is | A membership role in one project | A flag on the account (`user.is_admin`) |
| Who sets it | A project admin | Another instance admin, or `-create-admin` |
| Reaches | That project | Every project, plus users, teams, settings |

An instance administrator is the explicit root bypass for every project route.
This rule lives once in the evaluator, not in each handler. On `/shared`
routes, instance administrators follow their share grants instead of bypassing
them. The flag remains the bootstrap and recovery authority created by
`-create-admin`. Project and share roles are the configurable day-to-day
policy.

The last active instance administrator cannot be demoted or deleted. Attempting
to remove `is_admin` from or delete the last active administrator returns
`409`, including when two requests race concurrently.

Beyond the whole admin surface (user and team management, service accounts,
jobs, settings, the `/admin` pages), two checks that look like project powers
are instance-admin only: changing a project's `storage_quota_bytes` or
`owner_group_id`. The reason matches the limit rule below: both are ways
*out* of a team's quota, and the people a quota constrains are exactly the
people who would use them.

A project's storage backend is not part of this exception, because it is not
a project-admin power either. No caller, instance admin included, can change
it through the API. It is fixed at creation from the instance's configured
default, matching [Storage & retention](storage.md): moving a project's files
to a different backend is not implemented yet.

The project owner is always admin: creation writes an admin membership row for
the creator, and the member endpoints refuse to add, re-role, or remove the
account named as owner (`409` / `400` responses, not silent behavior).

---

## 4. Teams

A team is a group of accounts that can be addressed as a unit, can own
projects, and carries limits its projects inherit. Creating teams, editing
their membership, and setting their limits are instance-admin actions. Any
authenticated user can list teams and their members (the share dialog needs
that).

Two separate relationships between a team and a project:

- **Ownership** (`owner_group_id`): exactly one team, the one accountable for
  the project and the source of its limits. A team that still owns anything
  cannot be deleted. The API answers `409 group still owns projects` until
  the projects are transferred. This is a decision someone must make, not a
  side effect of deleting a team.
- **Access** (`team_project_access`): any number of teams, each with a built-in
  or custom project role. Losing access is not losing the project, so deleting
  a team with only access rows is fine. The rows cascade away.

!!! note
    Ownership confers **no role** by itself. A team can own a project and be
    unable to open it. Access rows are what let people in.

A member of a team can reach every project the team has access to, without a
membership row of their own. Where a person reaches a project through several
bindings, the permission sets are unioned. There is no "strongest role" rule,
which allows useful non-hierarchical custom roles without hidden escalation.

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
  on this instance" describes people. A service account is a credential a
  person made for a script. Putting it in the default team would silently
  grant that script whatever the team is granted, for as long as it exists.
  Access for a bot should be something someone decided: add it to a project
  or a real team by hand.
- **What it grants: nothing, by itself.** It owns no projects and sets no
  limits. A quota nobody asked for looks like a bug to whoever hits it first.

Its value is as an address: grant Everyone `viewer` access to a project, or
share a folder to it, and every human account gets that access in one action.
It is otherwise an ordinary group. No code path special-cases it. Re-running
`-create-admin` tops up membership (adds accounts not yet in it) but never
*replaces* it, so an administrator who deliberately removed someone does not
get them back. It can even be deleted, subject to the same `409` as any team
that still owns projects.

---

## 7. Managing members

Project admins (and instance admins, in any project) manage membership:

```bash
# Add, by email, with a membership role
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

The rules the handler adds on top of the `member.manage` gate:

- The owner cannot be added (they are already admin), re-rolled, or removed.
- You cannot remove yourself. There is no self-service leave endpoint.
- Adding an existing member is a `409`, not a silent role change.

Every change lands in the audit log: `member.add`, `member.update`, and
`member.remove`, visible to project members with `audit.read` at
`/p/{slug}/audit` and `GET /api/v1/projects/{slug}/audit`, and to instance
administrators at `/admin/audit`.

Personal access tokens and service accounts act within their owner's roles and
grants, further narrowed by the token's own scope: `read_only` (default
`true`), optional single-project restriction (`project_slug`), and explicit
`admin` scope for instance administration. Service accounts reach nothing until
explicitly added to a project, team, or share grant.
