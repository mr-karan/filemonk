---
title: Service accounts and automation
description: >-
  Give a CI job or integration its own FileMonk account and scoped token, use it
  over REST or WebDAV, and rotate or retire it without downtime.
---

# Service accounts and automation

Use a service account for a CI job, backup, or integration that needs to keep
working when a team member leaves. Give each job its own account so you can
change its access without interrupting other jobs.

For a script you run as yourself, create a [personal access token](../api/overview.md#personal-access-tokens-pats)
under **Account > Access tokens**. It uses your permissions and stops working
if an administrator deactivates your account.

## Create the account and grant project access

This example gives a reporting job read access to a project with the slug
`reports`. You need an instance administrator to manage the service account
and a project administrator to add members.

1. As an instance administrator, open **Administration > Service accounts**.
2. Select **New service account**, enter `Release reporter`, and select **Create**.
3. Copy the generated address on the account's token page. This address is
   also the WebDAV username. FileMonk sends no invitation.
4. As a project administrator, open the project menu (**⋮**) and select
   **Members**.
5. Under **Add a member**, paste the address. Choose **Viewer** and select **Add**.
   Check that the service account appears in the member list.

If the job must upload files, choose a [project role](../features/rbac.md)
that permits uploads and select **Read and write** when you issue the token.
Both the role and the token must permit the operation.

## Issue a token

1. Under **Administration > Service accounts**, select **Manage tokens** for
   `Release reporter`.
2. Select **New token**. Give the token a name you can recognize during
   rotation, such as `Release notes March`.
3. Enter `reports` in **Project slug**. Find the slug after `/p/` in the
   project's URL. Select **All its projects, including ones it joins later**
   only if the job needs every project the account can reach.
4. Keep **Read only** and **In 90 days**. Set a reminder to rotate before expiry.
5. Select **Create token**. Copy the token into your secret manager before
   you select **Done**. FileMonk shows the value once.

The list shows the token's scope, expiry, last use, and status. If you lose
the value, issue a replacement and revoke the lost token.

## Check access with curl

Use Bash. Set `FILEMONK_URL` to your HTTPS origin without a trailing slash.
Run the block and paste the token at the hidden prompt. Bash passes the
header to curl on standard input, so the value stays out of shell history
and command arguments.

```bash
set +x
FILEMONK_URL=https://files.example.com
read -rsp 'FileMonk token: ' FILEMONK_TOKEN
printf '\n'
printf 'Authorization: Bearer %s\n' "$FILEMONK_TOKEN" |
	curl --fail --silent --show-error --header @- "$FILEMONK_URL/api/v1/projects/reports"
unset FILEMONK_TOKEN
```

Look for `"slug":"reports"` in the JSON response. A project-scoped token can
read that project directly. It cannot list all projects.

## Run the check in CI

In GitHub Actions, store the token as a secret named `FILEMONK_TOKEN` and
the HTTPS origin as a variable named `FILEMONK_URL`. Add this step to a
trusted job that can reach FileMonk. Keep the secret out of jobs that run
untrusted pull request code.

```yaml
- name: Check access to reports
  shell: bash
  env:
    FILEMONK_URL: ${{ vars.FILEMONK_URL }}
    FILEMONK_TOKEN: ${{ secrets.FILEMONK_TOKEN }}
  run: |
    set +x
    printf 'Authorization: Bearer %s\n' "$FILEMONK_TOKEN" |
      curl --fail --silent --show-error --header @- --output /dev/null "$FILEMONK_URL/api/v1/projects/reports"
```

The step fails if FileMonk rejects the request. It prints neither the token
nor the project details.

## Connect over WebDAV

Point your [WebDAV client](../api/webdav.md) at
`https://files.example.com/dav/reports/`. Use the generated address as the
username and the token as the password. To check the mount from the same
Bash session, enter the address first. Paste the token at curl's password prompt.

```bash
read -rp 'WebDAV username: ' FILEMONK_USER
curl --fail --silent --show-error --user "$FILEMONK_USER" \
	--request PROPFIND --header 'Depth: 0' "$FILEMONK_URL/dav/reports/"
```

A successful request returns an XML multistatus response.

## Connect an AI agent

An unattended agent uses the service account's token at
`https://files.example.com/mcp`. Follow [Connect an AI agent](agents.md) from
"Set up your app".

## Rotate without downtime

1. While the first token still works, issue a second token with a distinct
   name and the same project and access settings.
2. Replace the secret in each job or client. Start a new run and check that
   it succeeds. Let runs that still use the first token finish.
3. In **Manage tokens**, check **Last used** for the new token. FileMonk
   updates this time at most once every five minutes.
4. Select **Revoke** beside the old token and confirm. The old token stops
   working immediately. The new token stays active.

If the new run fails, switch back to the first token while you check the
project and access settings. If a token leaks, revoke it immediately.

## Retire the account

Stop the job and remove its stored secrets. In **Administration > Service
accounts**, open the account's actions menu and select **Delete**. Confirm
only when every client has stopped using the account. Deletion removes all
its tokens and project memberships.

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| Issuing a token returns `project not found` | Check the slug. Add the generated address to the project's **Members** list, then retry. |
| A request returns `401` | Check for an expired or revoked token. For WebDAV, pair the token with the address of the account that owns it. |
| A request returns `403` | Check the project slug, the account's role, and the token's access. Use the project URL directly for a scoped token. |
| A token cannot list, issue, or revoke tokens | Sign in as an instance administrator to manage service account credentials. |
| A job still uses the old token | Check each runner's secret settings. Restart jobs that loaded the secret before rotation. |
