---
title: Roles and teams
description: >-
  Give people access to FileMonk projects with roles and teams, define custom
  roles, and understand instance administrators and personal workspaces.
---

# Roles and teams

A **role** says what someone can do in a project. A **team** gives a role to
several people at once and can carry limits. To share a single file or folder
instead of a project, see [Sharing](sharing.md).

## Project roles

| Role | Can do |
|---|---|
| `viewer` | View and download, and see the members and the trash |
| `editor` | Also upload, create folders, rename, move, delete, restore from the trash, share, and change the project's name, description, and default lifetime |
| `admin` | Also manage members and [webhooks](../guides/webhooks.md), delete from the trash for good, read the project's audit log, and delete the project |

The person who creates a project owns it and is always an `admin`. Nobody can
remove the owner or change their role.

If someone gets several roles in a project, for example one directly and one
through a team, the permissions add up.

### Add and remove members

Project administrators open **Members** in the project menu (**⋮**). From a script:

```bash
# Add someone by email address.
curl --fail-with-body -X POST https://files.example.com/api/v1/projects/marketing/members \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"email": "dev@example.com", "role": "editor"}'

# Change a role.
curl --fail-with-body -X PATCH https://files.example.com/api/v1/projects/marketing/members/dev@example.com \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"role": "viewer"}'

# Remove someone.
curl --fail-with-body -X DELETE https://files.example.com/api/v1/projects/marketing/members/dev@example.com \
  -H "Authorization: Bearer $FILEMONK_TOKEN"
```

You cannot remove yourself, and you cannot give a role that has permissions you
lack. Adding someone who is already a member returns `409`. The audit log records
every change.

### Custom roles

Instance administrators create roles under **Administration > Roles**. A role is
for projects or for [shared files and folders](sharing.md#give-a-person-or-team-access),
and you choose each permission. A role for sharing cannot include moving,
lifetimes, the trash, or the audit log. The built-in roles cannot be changed. You
cannot delete a role that someone has, including on an item in the trash.

## Instance administrators

An instance administrator manages users, teams, roles, and settings, and can open
every regular project. This is a property of the account and not a project role.

Create the first one with `-create-admin`, as in the
[quick start](../getting-started.md#2-create-your-account). Instance administrators
can then promote others under **Administration > Users**. FileMonk refuses to
demote, deactivate, or delete the last active one.

Only an instance administrator can set a storage limit on a project or a person,
or change which team owns a project.

## Teams

Instance administrators create teams, choose their members, and set their limits
under **Administration > Teams**. The API calls a team a group.
Everyone who can sign in can see the teams and their members, because the share
dialog lists them.

A team can relate to a project in two ways:

- **Access** gives every member of the team a role in the project. Several teams
  can have access.
- **Ownership** names the one team that is responsible for the project. It gives
  the members no role, so add access as well. You cannot delete a team that owns
  projects.

### Team limits

A team can set a limit on the storage of each project, the size of one file, and a
default lifetime for new files. The limits apply to the project the team owns and
to each project it has access to. If several teams set the same limit, the lowest
value applies. An empty limit leaves the decision to the other teams and the
instance.

[Limit precedence](storage.md#limit-precedence) shows the full order.

### The Everyone team

When `-create-admin` creates an account, it also creates a team called
**Everyone** if there is none, and adds every person who has an account at that
time. Service accounts are not in it.

FileMonk adds nobody to it after that. A person who signs up with SSO, or whom an
administrator invites, is in the team only if an administrator adds them, under
**Administration > Teams** or **Administration > Users**, or while approving the
sign-up. Check the members before you use the team to give access.

The team gives no access until you use it, for example to let its members view a
handbook project or a shared folder.

### Team changes in the audit log

| Action | Label | Recorded when |
|---|---|---|
| `team.create` | Created team | A team is created. Includes its name and `description`. |
| `team.update` | Updated team | The name, description, or limits change. Includes the old and new values. |
| `team.delete` | Deleted team | A team is deleted. Includes `project_roles`, the access that ended with it. Each file or folder share of the team ends with a `share.revoke` event. |
| `team.member.add` | Added team member | A person joins a team. Includes their name and `email`, the `team`, and `project_roles`, the roles that they get. |
| `team.member.remove` | Removed team member | A person leaves a team. Includes the same details. |
| `team.access.grant` | Gave team access | A team gets a role in a project. Includes `new_role`. |
| `team.access.update` | Changed team role | The role of a team in a project changes. Includes `old_role` and `new_role`. |
| `team.access.revoke` | Removed team access | A team loses its role in a project. Includes `old_role`. |

To see them all, choose **Team** as the action in the instance audit log. The three
`team.access` events are also in the audit log of the project.

If you change a person's teams under **Administration > Users**, the log has one
`user.groups.update` event with their new teams. If you choose teams while you approve
a sign-up, they are in the `user.approve` event.

## Personal workspaces

If an administrator turns on **My files** under **Administration > Settings >
Files**, each person can open a private workspace in the sidebar.

The owner can upload, use WebDAV, share single files and folders, and read the
workspace's audit log. The workspace cannot have members or teams.

**What administrators can see.** An instance administrator cannot open someone's
workspace, not even with an administrator token. They can see who has one, how much
it stores, its limit, and the number of files. File and folder names are hidden in
the instance audit log.

**What this does not protect against.** Someone who controls the server, the
database, the mail server, or the single sign-on provider can sign in as another
person. An administrator can also add themselves to a team that you share with, and
can open the invitation of an account that has not joined yet. Share personal files
only with people who have joined, and with teams whose administrators you trust.

**When someone leaves.** Deactivate the account under **Administration > Users**.
This freezes the workspace and suspends its links and shares. Reactivating the
account brings them back. Deleting the account moves the workspace to the trash.

Turning **My files** off hides it from the sidebar and stops new workspaces.
Owners still find an existing one under **All projects**.

If an administrator deletes the workspace of an active person, that person can
create a new one only after the trash has deleted the old one. If trash retention
is `0`, that never happens.

## Tokens and service accounts

A token can only narrow the roles and grants of the account that owns it.
Tokens default to read-only access. Set `project_slug` to restrict a token
to one project. Only an instance administrator's personal token can include
`admin` access, and only without a project restriction.

A [service account](../guides/service-accounts.md) has its own memberships
and grants. It inherits nothing from the administrator who creates it.
Add its generated address to a project before issuing a token for that
project. A share grant alone does not give the account project membership.
