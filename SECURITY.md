# Security policy

## Supported versions

FileMonk is at v0.1.0. Only the latest tagged release gets security fixes.
There are no long-term support branches and there will not be any until the
project reaches 1.0.

## Reporting a vulnerability

Do not open a public issue for a security problem.

Use GitHub's private vulnerability reporting on this repository
(Security tab, then "Report a vulnerability"). If that is unavailable, email
hello@mrkaran.dev with `filemonk security` in the subject.

Include what you need to make the problem reproducible:

- The version or commit you tested.
- Your configuration, with credentials removed.
- The request or steps that trigger it, and what you got back.
- What an attacker gains.

I will acknowledge within 72 hours. Expect a fix or a written explanation of
why it is not one within 14 days for anything that lets an unauthorised
caller read, write, or delete another tenant's files.

## Scope

FileMonk stores files for teams and enforces who may read them, so the
interesting reports are about the access-control boundaries:

- Reading or writing a file without a membership or grant that permits it.
- Escalating a viewer or editor grant into project membership.
- Bypassing a share link's password, expiry, or download limit.
- Recovering a storage credential or an SMTP password from the API, logs, or
  an audit entry. These are sealed with a host-bound keyring and should never
  appear in a response.
- Reading or replaying an invitation or password-reset token, including
  through a proxy log or `Referer` header.
- Path traversal out of a project's storage prefix, over the REST API or
  WebDAV.

Out of scope:

- Findings that need an administrator account. An administrator can already
  read every file by design.
- Missing rate limits on authenticated endpoints. Only the anonymous auth
  endpoints are rate limited, and that is deliberate.
- Denial of service through large uploads or expensive queries. Set the
  configured limits and put FileMonk behind a reverse proxy.
- Anything in `docker-compose.yml`. It ships weak development credentials on
  purpose and is not a production deployment.

## What FileMonk assumes

Knowing the trust model saves you time on a report I will close as intended
behaviour:

- FileMonk is single-tenant. One organisation per install.
- TLS terminates at a reverse proxy in front of the binary. FileMonk does not
  serve HTTPS itself.
- `server.trusted_proxies` must list your proxy. Client addresses drive the
  auth rate limits, so an empty list behind a proxy makes them useless.
- The email domain allowlist restricts who may hold an account. It is not
  authentication.
- An access token stays valid for up to 15 minutes after a password reset
  revokes its session. This window is known and accepted.
