---
title: Roadmap
description: >-
  Planned work on FileMonk: malware scanning, passkeys, notifications and webhooks,
  external shares by email, and audit forwarding.
---

# Roadmap

This is the work planned next, in no fixed order and without dates. To suggest
something or help with an item, [open an issue](https://github.com/mr-karan/filemonk/issues).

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
