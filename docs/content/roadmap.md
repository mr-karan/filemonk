---
title: Roadmap
---

# Roadmap

FileMonk is a focused file-sharing server: one Go binary, one PostgreSQL
database, and one instance-wide storage backend. Nothing below is a scheduled
commitment. These notes describe the work that fits the existing model and the
areas the project will not add.

## Planned direction

- **Malware and DLP scanning before publication.** Hold completed uploads in a
  non-visible state until an external scanner (such as ICAP or ClamAV) marks
  the object clean, rejected, or quarantined. Fail closed when a scanner is
  unreachable.
- **MFA and passkeys for local accounts.** Add WebAuthn passkeys and TOTP with
  single-use recovery codes and an instance policy to require MFA for
  administrators or all local accounts.
- **Notifications and signed webhooks.** Write event outbox rows in the same
  database transaction as the file or share change, deliver HMAC-signed HTTP
  webhooks with bounded retries, and restrict destinations by administrator
  allowlists.
- **Email-authenticated external shares and finer share governance.** Support
  public links limited to named email recipients verified by one-time codes,
  plus team and project rules for allowed share scopes, expiry ceilings, and
  source CIDRs.
- **External audit forwarding.** Forward audit entries through the same
  transactional outbox to an external collector or append-only audit bucket.
- **Granular instance-administrator roles.** Split full instance
  administration into explicit operational capabilities while keeping a full
  administrator role.
- **WebDAV locking and OIDC claim mapping.** Add PostgreSQL-backed `LOCK` and
  `UNLOCK` leases for WebDAV clients that require them, and map verified OIDC
  claims to teams.

## Out of scope

These features belong in separate products or infrastructure layers and will
not be added to FileMonk:

- **Desktop sync clients.** FileMonk serves browser transfers, REST API
  clients, and WebDAV mounts.
- **Built-in SFTP, FTP, or FTPS.** Serving SSH or FTP protocols adds a
  separate network, key-management, and firewall model.
- **Online office editing or collaboration suites.** No WOPI integration,
  calendars, mail client, or document editors.
- **Per-object KMS or per-user storage backends.** Every project uses the
  instance-wide storage backend, and object encryption belongs to the storage
  layer.
- **Multi-tenancy.** One FileMonk install serves one organization.
- **Arbitrary command plugins or unrestricted scripting.** Automation stays on
  typed HTTP APIs and bounded webhook payloads.
