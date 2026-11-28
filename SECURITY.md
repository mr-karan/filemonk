# Security policy

## Supported versions

Only the latest tagged release gets security fixes. There are no long-term
support branches until the project reaches 1.0.

## Reporting a vulnerability

Do not open a public issue for a security problem.

Use GitHub's private vulnerability reporting on this repository
(**Security** tab, then **Report a vulnerability**). If that is unavailable,
email `hello@mrkaran.dev` with `filemonk security` in the subject.

Include what you need to make the problem reproducible:

- The version or commit you tested.
- Your configuration, with credentials removed.
- The request or steps that trigger the issue, and the response you received.
- What an attacker gains.

I will acknowledge reports within 72 hours. Expect a fix or a written
explanation within 14 days for any issue that lets an unauthorized caller read,
write, or delete another project's or user's files.

## Scope

FileMonk stores files for teams and enforces who may read them. High-priority
reports cover access-control and credential boundaries:

- Reading or writing a file without a membership or grant that permits it.
- Escalating a viewer or editor grant into project membership.
- Bypassing personal access token read-only, project, or admin scopes.
- Bypassing a share link's password, expiry, or download limit.
- Bypassing CSRF protection or framing restrictions, or executing scripts in
  file previews.
- Recovering a storage credential or an SMTP password from the API, logs, or an
  audit entry. These values are sealed with a host-bound keyring and should
  never appear in a response.
- Reading or replaying an invitation or password-reset token, including through
  a proxy log or `Referer` header.
- Path traversal out of a project's storage prefix over the REST API or WebDAV.

Out of scope:

- Findings that require an instance administrator account. An instance
  administrator can already read every project by design.
- Missing rate limits on authenticated endpoints. Only anonymous authentication
  and public share endpoints are rate limited.
- Denial of service through large uploads or expensive queries. Set the
  configured limits and put FileMonk behind a reverse proxy.
- Anything in the root `docker-compose.yml`. It ships weak development
  credentials on purpose and is not a production deployment.

## What FileMonk assumes

Knowing the trust model saves time on reports that describe intended behavior:

- FileMonk is single-tenant. One organization runs one install.
- TLS terminates at a reverse proxy in front of the binary. FileMonk does not
  serve HTTPS itself.
- `server.trusted_proxies` must list your reverse proxy. Client addresses drive
  the authentication and public share rate limits, so an empty list behind a
  proxy causes all clients to share one bucket.
- Built-in rate limits are stored per replica in process memory. Multi-replica
  deployments that need a cluster-wide ceiling should enforce it at the proxy.
- The email domain allowlist restricts who may hold an account. It is not
  authentication.
- Logging out revokes the refresh token, while the current JWT access token
  stays valid until expiry (15 minutes by default). Changing or resetting a
  password increments `password_version` and invalidates prior access tokens
  immediately.
