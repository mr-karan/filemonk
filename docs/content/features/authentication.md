---
title: Authentication
description: >-
  Set up FileMonk invitations, passwords, OIDC single sign-on, and sign-up with
  approval, and recover an account that cannot sign in.
---

# Authentication

FileMonk supports local passwords, OpenID Connect (OIDC) single sign-on, or
both at once. New installations start invite-only with password sign-in
enabled. When OIDC is configured, the sign-in page adds one button per provider
above the password form, and administrators can optionally turn password
sign-in off once they have verified their own SSO access.

---

## 1. Sign-in methods

- **Local passwords** work out of the box. Administrators create accounts under
  **Administration > Users** and hand over a single-use invitation link (or let
  the configured mail relay deliver it).
- **OIDC single sign-on** is configured in `config.huml` (or `FILEMONK_*`
  environment variables) under `auth.oidc.<name>` and enabled with
  `features.enable_oidc: true`. Every flow uses Authorization Code with `S256`
  PKCE, `state`, and `nonce` stored in an `HttpOnly` flow cookie
  (`__Host-fm_oidc` over HTTPS, `fm_oidc` over plain HTTP).
- **Both together** is the default when OIDC is enabled. One account can hold
  both a local password and a linked SSO identity.

For scripts and CI jobs, an instance administrator can create a
[service account](../guides/service-accounts.md). It authenticates with an
access token over REST or WebDAV. It has no password, invitation, or SSO
sign-in. Only a signed-in instance administrator can issue, list, or revoke
its tokens.

By default, `features.enable_registration` is `false`. Turning on OIDC does not
open self-registration: an administrator still invites each person, and their
first SSO sign-in links the external identity to that invited account.

---

## 2. How an identity becomes an account

After verifying the ID token signature, issuer, audience, expiry, and nonce
(falling back to the provider's UserInfo endpoint when the ID token omits
`email`), FileMonk resolves the identity in order:

1. **Policy gates.** The identity must carry a non-empty `sub`, a valid email
   address, and `email_verified` set to `true` (boolean `true` or the string
   `"true"`). If the email domain allowlist is non-empty, the verified email's
   domain must be in it.
2. **Existing identity match.** If an active account already matches
   `(oidc_issuer, oidc_subject)`, that account signs in. FileMonk does not
   overwrite the stored local email if the IdP's email changed; the differing
   `email_claim` is recorded in the sign-in audit event instead.
3. **Legacy upgrade.** A binding made before v0.1.2, stored under
   `(oidc_provider, oidc_subject)` with no `oidc_issuer`, is upgraded in place
   with the verified issuer.
4. **First-time link by email.** If an active human account matches the
   verified email and has no linked SSO identity yet, FileMonk links it and
   expires any outstanding invitation or password-reset tokens in the same
   transaction. Service accounts are never linked.
5. **Identity conflict.** If an account with that email is already linked to a
   *different* `(issuer, subject)` (for example, an address was reassigned or
   recreated at the IdP), sign-in is refused. An administrator can clear the
   old binding with **Unlink SSO identity** under **Administration > Users**
   (or `DELETE /api/v1/users/{id}/identity`), or delete the account.
6. **Self-registration.** If no account matches, sign-in is refused unless
   `features.enable_registration` is `true` **and** a domain list admits the
   address. Newly provisioned accounts are non-admin, have no password, and
   belong to no projects until added. See [Sign-up](#sign-up) for limiting who
   can register and requiring approval.

### Denial messages

Callback failures always redirect to `/login?sso_error=<code>` and render a
fixed message. Text supplied by the identity provider is never displayed.

| Code | Message shown on `/login` | Cause |
|---|---|---|
| `domain_not_allowed` | Your email domain is not allowed on this instance. | The verified email domain is not in `allowed_email_domains`. |
| `email_unverified` | Your identity provider did not supply a verified email address. Verify it there and try again. | The IdP omitted `email`, or did not send `email_verified=true`. |
| `no_account` | There is no account for your address. Ask an administrator for an invitation. | No account exists and self-registration is off or does not admit the domain, the account is deactivated or was declined, or the address belongs to a service account. |
| `pending_approval` | Your account is waiting for an administrator to approve it. | The account was created on first sign-in and nobody has approved it yet. |
| `identity_conflict` | This address already belongs to an account linked to a different identity. Ask an administrator. | The account is already linked to another `(issuer, subject)`. |
| `cancelled` | Sign-in was cancelled. | The IdP returned `error=access_denied`. |
| `rate_limited` | Too many attempts. Try again shortly. | The client address exhausted `rate_limit.login_attempts`. |
| `failed` | Sign-in could not be completed. Try again. | State mismatch, missing/expired flow cookie, code exchange failure, or invalid ID token. |

### Audit actions

| Action | Label | Recorded when |
|---|---|---|
| `user.oidc.login` | Signed in with SSO | A session is issued via OIDC. Includes `provider`, `issuer`, and `email_claim` when the claim differs from the stored email. |
| `user.oidc.link` | Linked SSO identity | First-time email link or legacy issuer upgrade. Includes `provider`, `issuer`, and `subject`. |
| `user.oidc.denied` | SSO sign-in denied | Policy denial after a verified ID token. Includes `provider`, `issuer`, `subject`, `email`, `email_verified`, and `reason`. |
| `user.oidc.unlink` | Unlinked SSO identity | An administrator unlinks an account's SSO identity. Includes `email`, `provider`, and `issuer`. |
| `user.register` | Signed up | Auto-provisioned SSO account. Includes `provider`, `issuer`, and `pending_approval`. |
| `user.approve` | Approved user | An administrator approves a sign-up. Includes `email` and `groups`. |
| `user.decline` | Declined user | An administrator declines a sign-up. Includes `email`. |
| `user.admin.grant` | Gave administrator rights | An account becomes an administrator. Includes `name` and `email`. |
| `user.admin.revoke` | Removed administrator rights | An account stops being an administrator. Includes `name` and `email`. |
| `user.delete` | Deleted user | An administrator deletes a person's account. Includes `name` and `email`. |
| `user.create` | Created user | An administrator or `-create-admin` creates an account. Includes `email` and `is_admin`. |
| `user.update` | Updated user | An administrator changes a person's name, or the storage quota or personal workspace quota of an account. Includes the old and new values. |
| `user.password.login` | Signed in with a password | A session is issued for an email address and password. A refused sign-in is only counted in `filemonk_auth_attempts_total{method="password"}`. |
| `user.password.change` | Changed password | Someone changes their own password, or `-create-admin` sets the password of an existing account. |
| `user.logout` | Signed out | Someone ends their session. |
| `app.connect` | Connected app | Someone lets an [app](../guides/agents.md) use their files. Includes the app's `name` and `client_id`, `redirect_uri`, `read_only`, and `project_id`. |
| `app.disconnect` | Disconnected app | Someone disconnects an app, or FileMonk does because the password was reset, or because a used code or renewal token was sent again. FileMonk's entries have a `reason`. |

Entries from `-create-admin` name **Command line** instead of a person. An entry
never holds a password or a token. If a request was made with an access token, the
entry has its ID in `token_id`. An entry about a token has the ID of that token in
`token_id`, and the ID of the token used for the request in `actor_token_id`. A
request from a connected app has `connection_id` instead.

`user.oidc.link` and `user.register` are saved together with the account. If the
entry cannot be written, that first sign-in fails with `failed` and can be tried
again. Later sign-ins do not depend on the audit log.

Protocol failures before a verified token (such as a bad state cookie or an
invalid authorization code) are logged as warnings and counted in
`filemonk_auth_attempts_total{method="oidc"}`, but are not written to the audit
log so unauthenticated traffic cannot flood it.

---

## 3. Email domain allowlist

Edit the allowlist under **Administration > Settings > Accounts**
(`allowed_email_domains`).

- **Empty list (default):** invitations are not restricted by domain, and
  existing invited or linked accounts can sign in through SSO on any domain.
  **Self-registration creates no accounts while the list is empty**, even if
  `features.enable_registration` is `true`.
- **Non-empty list:** checked whenever an administrator invites an account
  **and on every SSO sign-in** (new, linking, and returning users alike).
  Removing a domain stops SSO users on that domain from signing in again.
  Existing password-only accounts are not affected by allowlist changes.

### Sign-up

Two more settings on the same page control self-registration. Neither has an
effect while `features.enable_registration` is `false`.

- **Sign-up domains** (`registration_email_domains`) limits which verified
  addresses can create their own account. Leave it empty to use the allowlist
  above. When the allowlist is not empty, each sign-up domain must also be on
  it. An administrator can still invite anyone the allowlist admits.
- **Ask an administrator to approve new accounts** (`registration_requires_approval`, off by
  default) creates new accounts without access. The person sees "Your account
  is waiting for an administrator to approve it." until somebody approves them.
  Invited people skip approval.

People waiting for approval are listed under **Administration > Users > Waiting
for approval**, and administrators see their number in the navigation. With a
mail relay configured, every administrator who has signed in gets an email for
each sign-up, and the person gets one when they are approved.

**Approve** lets you pick the teams the person joins, for one account or
several at once. **Decline** leaves the account deactivated, so signing in again
does not create another request. Reactivate the account to change your mind.

---

## 4. Turning off password sign-in

Administrators can disable password sign-in under **Administration > Settings >
Accounts** (`password_login_enabled`).

- The setting only takes effect while `features.enable_oidc` is `true` and at
  least one provider is configured.
- Turning it off is refused unless OIDC is active **and** the administrator
  making the change already has a linked SSO identity. This guarantees at least
  one administrator can sign in through the IdP.
- While disabled: password login (HTML form and `POST /api/v1/auth/login`),
  invitation redemption (`POST /api/v1/auth/invite/redeem`), and password reset
  requests are refused, `/login` shows only the SSO buttons, and `/invite` and
  `/reset` redirect to `/login`. Personal access tokens and WebDAV (which use
  PATs) are unaffected.

### Password recovery without SMTP

In **Administration > Users**, select **New invitation link** to copy a fresh
invitation link for an account that has yet to join. For a joined account,
**Reset password** sends a link to the user's email address and requires SMTP.

If SMTP is unavailable, set `FILEMONK_ADMIN_PASSWORD` to the new password in
the CLI environment on the FileMonk host. Run the command that matches the
account's current role.

- For a member, run `filemonk-server -config config.huml -create-admin member@example.com -admin=false`.
- For an administrator, run `filemonk-server -config config.huml -create-admin admin@example.com -admin=true`.

The `-admin` flag sets the account's role. Omitting it grants administrator
rights.

### Break-glass recovery

If your identity provider is unavailable and password sign-in was turned off:

1. Set `FILEMONK_FEATURES__ENABLE_OIDC=false` (or `enable_oidc: false` in
   `config.huml`) and restart FileMonk. When OIDC is off,
   `password_login_enabled` is ignored and password sign-in works again.
2. If no administrator remembers a local password, reset one from the server:

   ```bash
   FILEMONK_ADMIN_PASSWORD='a-strong-temporary-password' \
     filemonk-server -config config.huml -create-admin admin@example.com
   ```

3. Sign in with that password and turn **Allow password sign-in** back on in
   **Admin → Settings → Accounts**. The stored value is still off, so skipping
   this step turns passwords off again the moment you re-enable OIDC.
4. Re-enable OIDC and restart.

---

## 5. Logout and offboarding

Signing out (`POST /logout` or `POST /api/v1/auth/logout`) revokes the
FileMonk refresh token and clears the local session cookies. FileMonk does not
call the IdP's `end_session_endpoint` and does not implement back-channel
logout.

Two consequences follow:

- **Silent re-login:** after signing out of FileMonk, clicking the SSO button
  signs back in immediately while your IdP session is still active.
- **Offboarding:** FileMonk does not poll the IdP after issuing a session. To
  remove someone's access immediately, delete their FileMonk account under
  **Administration > Users** (their refresh tokens, personal access tokens,
  connected apps, and access are revoked immediately; without deletion, an existing session lasts
  until its refresh token expires).

---

## 6. Zitadel walkthrough

This example connects `https://files.example.com` to a Zitadel instance at
`https://auth.example.com`.

### 1. Create the application in Zitadel

1. In the Zitadel Console, open **Projects** and select (or create) a project
   for FileMonk.
2. Under **Applications**, click **New**.
3. Give the application a name (for example `FileMonk`), choose type **Web**,
   and click **Continue**.
4. Choose authentication method **Code** (confidential client with a client
   secret; FileMonk also sends `S256` PKCE on every request). A **PKCE**
   application with no client secret also works — leave `client_secret` empty
   in `config.huml`.
5. Under **Redirect Settings**:
   - Add **Redirect URI**:
     `https://files.example.com/api/v1/auth/callback/zitadel`
     (the final path segment must match the provider key under `auth.oidc` in
     `config.huml`).
   - Leave **Post Logout URIs** empty.
   - Leave **Development Mode** off in production. Turn it on only when testing
     locally with an `http://localhost` redirect URI.
6. Confirm and save the **Client ID** and **Client Secret** shown once.

### 2. Optional application and project settings

- **User Info inside ID Token (optional):** under the application's **Token
  Settings**, you may enable **User Info inside ID Token**. Without it, Zitadel
  omits `email` from the ID token and FileMonk fetches `email` and
  `email_verified` from Zitadel's UserInfo endpoint automatically.
- **Verified emails:** every user signing in must have a verified email address
  in Zitadel (`email_verified: true`).
- **Restrict who can authenticate (recommended):** in the FileMonk project's
  general settings, enable **Check authorization on Authentication**, so only
  users granted a role in the project can complete sign-in. **Check for Project
  on Authentication** is a separate setting: it requires the user's
  organisation to have been granted the project. Label wording varies between
  Zitadel versions.

### 3. Configure FileMonk

Confirm the exact `issuer` string by fetching
`https://auth.example.com/.well-known/openid-configuration` (no trailing slash)
and put it in `config.huml`:

```huml
auth::
  oidc::
    zitadel::
      issuer_url: "https://auth.example.com"
      client_id: "123456789012345678@filemonk"
      client_secret: "..."
      display_name: "Acme SSO"
      scopes::
        - "openid"
        - "profile"
        - "email"

features::
  enable_oidc: true
  enable_registration: false
```

FileMonk requests `openid`, `profile`, and `email` by default, and reads the
`sub`, `email`, `email_verified`, `name`, and `picture` claims.

Restart FileMonk, then open **Administration > Settings > Accounts** and set
`allowed_email_domains` (for example `example.com`). Invite users under
**Administration > Users**, or set `features.enable_registration: true` and
restart if you want verified users in the allowed domains to provision accounts
on first sign-in.

---

## 7. Other OIDC providers

Any OpenID Connect provider that serves `/.well-known/openid-configuration`
over HTTPS (or loopback HTTP in development) works with the same
`auth.oidc.<name>` block. The built-in `google` and `github` provider names
also remain available and pass through the same verification, email allowlist,
and audit rules.

Providers that do not supply `email_verified: true` (in either the ID token or
the UserInfo response) are refused. There is no per-provider override.

---

## 8. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| IdP shows a redirect URI mismatch | FileMonk sends `{server.base_url}/api/v1/auth/callback/<name>`, or the same path on the entry in `server.additional_base_urls` that the person signed in on. Verify `server.base_url` has no wrong scheme/port and that `<name>` matches the key under `auth.oidc`. |
| Server refuses to start with an issuer mismatch or discovery error | `issuer_url` must match the exact `issuer` value in `/.well-known/openid-configuration` (check trailing slashes and scheme) and be reachable from the FileMonk host at boot. |
| Redirected to `/login` with "Your identity provider did not supply a verified email address" | The user's email is unverified in the IdP, the `email` scope was omitted, or the IdP does not assert `email_verified: true`. |
| Callback fails with "Sign-in could not be completed" despite valid credentials | Check server logs (`slog.Warn`) for `id_token` expiry or signature errors caused by host clock skew; sync NTP on the FileMonk host. |
