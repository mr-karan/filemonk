---
title: Roadmap
---

# Roadmap

Nothing here is committed or scheduled. It is the list of product and security
work considered worth doing, kept in the open so anyone can see where FileMonk
is likely to go and argue with it before it is built.

Each item below is a capability teams running a shared file server keep asking
for, written down with the design constraints it has to respect. FileMonk
should stay a focused file-sharing service: one Go binary, PostgreSQL, and an
instance-wide storage backend. Anything that would turn it into a platform
belongs in the non-goals at the end.

---

## 1. Existing baseline

FileMonk already has most of the groundwork these build on:

- S3-compatible and local storage, selected instance-wide
- TUS resumable uploads, staged in durable, immutable blocks
- WebDAV
- REST API, personal access tokens, and service accounts
- OIDC and local-password authentication
- Projects, teams, RBAC, inherited limits, and quotas
- Public file/folder links with passwords, expiry, download limits, and
  revocation
- Anonymous write-only file drops
- Authenticated user/team grants
- Per-file, folder, team, and instance retention defaults
- Trash, restore, delayed object deletion, and preservation of WebDAV
  overwrites
- SHA-256 recording and background integrity sampling
- Searchable/exportable audit history and user activity
- Prometheus metrics, health endpoints, background jobs, and job leases
- Structured previews for CSV, TSV, Markdown, and JSON, plus ZIP archive
  browsing and single-member download
- Upload recovery across a browser reload, with seven-day completion receipts
- Upload conflict policies (replace, keep both, skip) as a batch default with
  per-file overrides
- Server-side search filters on MIME type, uploader, modified date, size, and
  entry kind, applied before pagination with bookmarkable URLs
- File version history, with a per-instance limit defaulting to 10 versions
  including the current one

The additions below should build on those controls rather than introduce a
second authorization, storage, transfer, or audit model.

---

## 2. Design principles

1. **One authorization model.** New browser, API, WebDAV, and future protocol
   entry points must use the same project roles and resource grants.
2. **One storage policy.** Do not reintroduce per-user or per-project backend
   selection. The configured instance backend remains authoritative.
3. **Hidden until safe.** Content requiring validation must not be visible or
   downloadable before it passes.
4. **Fail closed at security boundaries.** A scanner, identity check, or policy
   failure must not silently publish content or broaden access.
5. **Curated automation, not arbitrary execution.** Prefer typed actions over
   command plugins, which open the door to RCE and SSRF.
6. **Every action is attributable.** New workflows must write durable audit
   events and bounded operational metrics.
7. **Preserve recoverability.** Approval, scanning, retention, and automation
   must respect trash, object-deletion grace periods, and backup invariants.
8. **Keep secrets and physical storage details out of anything a user sees.**

---

## 3. Highest-value additions

### 3.1 Malware and DLP scanning before publication

**Priority:** 1

Anonymous drops and external uploads are the highest-risk content-ingress
paths. Completed uploads should remain hidden until a malware or DLP decision
has been made.

Recommended model:

1. Finish receiving the object but retain it in a non-visible `pending_scan`
   state.
2. Queue a scan after upload finalization. Support an ICAP service first, with
   ClamAV as a possible deployment option.
3. Stream through the storage abstraction so S3 objects do not need to be
   copied onto durable local disk.
4. Transition atomically to one of:
   - `clean` and visible.
   - `rejected`, with the object queued for deletion after the normal grace
     period.
   - `quarantined`, available only to authorized security administrators.
5. Audit the scanner, policy version, result, duration, and final disposition.
6. Expose queue depth, latency, errors, rejected objects, and quarantined
   objects as metrics.

Policy should be selectable by ingress path or project, but a project must
not be allowed to weaken an instance-enforced policy. Scanner outages should
fail closed. Retry should be bounded and observable, with no state where an
unscanned object becomes visible because a worker timed out.

### 3.2 MFA and passkeys

**Priority:** 2

Local-password accounts, especially instance administrators, need a second
factor. Prefer WebAuthn/passkeys, with TOTP available for compatibility.

Required controls:

- Enforce MFA for instance administrators.
- Allow an instance policy to require MFA for all local accounts.
- Single-use recovery codes, shown once and stored hashed.
- Reauthentication before changing factors or generating recovery codes.
- Administrator-assisted recovery with a distinct permission and audit event.
- Revoke existing sessions when factors are reset.
- Rate-limit challenge and recovery endpoints.
- Do not weaken OIDC sessions. Where OIDC is used, rely on and document the
  IdP's MFA and authentication-context policy.

### 3.3 Scoped API tokens

**Priority:** 3

Personal access tokens currently carry the account's complete authority. Add
least-privilege scopes for personal tokens and service accounts.

Proposed token restrictions:

- One or more projects.
- Allowed actions such as read, download, upload, modify, share, or administer.
- Expiry, with a configurable default and maximum lifetime.
- Optional source CIDRs.
- Optional WebDAV use.
- Last-used timestamp and source address.
- Explicit revocation reason and actor for administrator revocation.

The token's effective permissions must be the intersection of its scope and
the account's current permissions. A token must never preserve access the
account has since lost. New token material remains visible only once and is
stored hashed.

### 3.4 Notifications and signed webhooks

**Priority:** 4

Add project-configurable notifications for events such as:

- Upload completed, scanned, rejected, or approved.
- Download requested where the application can observe it.
- File moved, deleted, restored, or purged.
- Share created, accessed, expired, or revoked.
- Quota thresholds.
- Membership and role changes.
- Background-job and retention failures.

Delivery architecture:

1. Write the domain change, audit row, and outbox row in the same transaction.
2. Deliver asynchronously with bounded exponential backoff.
3. Sign webhook payloads with an HMAC secret and include an event ID,
   timestamp, schema version, and idempotency key.
4. Keep a delivery history and dead-letter state with manual replay.
5. Restrict destinations by scheme, resolved address, and administrator-owned
   allowlists. Re-resolve safely to prevent DNS-rebinding SSRF.
6. Block loopback, link-local, metadata-service, and internal destinations
   unless explicitly allowed at instance level.
7. Redact credentials and never include share tokens or presigned URLs by
   default.

Start with fixed event payloads and email/HTTP actions. Do not add arbitrary
commands or a general-purpose template engine.

### 3.5 Email-authenticated external shares

**Priority:** 5

A public link is a bearer credential even when a password is sent through a
second channel. Add shares restricted to named email recipients.

Suggested flow:

1. The owner specifies one or more recipient addresses.
2. The recipient opens the link and enters their email address.
3. FileMonk always returns the same response, whether or not the address is
   eligible.
4. An eligible recipient receives a short-lived one-time code.
5. Successful verification creates a short share session bound to the share
   and recipient, not a reusable global account session.

Optional policy:

- Recipient-domain restrictions.
- Source IP/CIDR restrictions.
- Legal-agreement text and acceptance timestamp.
- Read, write-only, or read/write scope.
- Access and upload limits.
- Maximum session lifetime.
- Forced re-verification after an administrator changes the share.

Store OTPs hashed, rate-limit by share, recipient, and source address, and
avoid revealing the recipient list. Audit accesses using the verified external
identity.

### 3.6 Share governance

**Priority:** 6

Extend the existing instance password and expiry policies with organization
and team governance:

- Allowed and denied shareable subtrees.
- Allowed share scopes: read, write-only, and read/write.
- Required passwords or email authentication by project/team.
- Maximum and default expiry.
- Allowed recipient domains.
- Source CIDRs.
- Inactivity warnings and automatic expiry.
- Delegated share management for a team.
- Enforced ownership so a share remains manageable when its creator is absent.
- Immediate reevaluation of existing shares when policy becomes stricter.

The most restrictive applicable instance, team, and project policy should win.
Denied policy must take precedence over a user-provided allow. Existing shares
that no longer satisfy policy should resolve as unavailable without exposing
why.

### 3.7 External audit forwarding

**Priority:** 7

The database audit log is searchable and exportable, but organizations may
need a copy outside the application trust boundary.

Use the same transactional-outbox pattern as webhooks to forward audit events
to one or more of:

- SQS or Kafka for SIEM ingestion.
- A controlled HTTP collector.
- A dedicated append-only S3 audit bucket.

Requirements:

- Stable event IDs and schema versions.
- At-least-once delivery and consumer idempotency.
- Delivery lag, retry, drop, and dead-letter metrics.
- Explicit redaction of secrets and bearer credentials.
- Retention independent of the FileMonk database.
- Optional hash chaining or signed batches for tamper evidence.

### 3.8 Granular instance-administrator roles

**Priority:** 8

The current `is_admin` flag grants everything on the instance. Introduce
capabilities that can be combined into operational profiles, while preserving
a full administrator role.

Candidate capabilities:

- View/create/edit/disable users.
- Issue invitations and recover accounts.
- Manage teams and project ownership.
- View/export instance audit history.
- Manage share and security policies.
- Manage SMTP and storage settings.
- Operate background jobs.
- Manage scanner and webhook configuration.
- View system status without changing it.

Example profiles:

- User administrator.
- Project administrator.
- Helpdesk/recovery operator.
- Audit-only reviewer.
- Security administrator.
- Operations administrator.
- Full administrator.

The server must enforce capabilities. Hiding controls is not authorization.
Sensitive actions such as changing storage credentials, SMTP credentials, MFA,
or another administrator's privileges should require recent reauthentication.

---

## 4. Useful second phase

### 4.1 Retention archives and reports

FileMonk currently expires content into trash and eventually purges it. Add an
optional archive disposition that moves content to a dedicated prefix or
storage class before purge.

Include:

- Folder-scoped policies.
- Archive versus delete disposition.
- Dry-run mode.
- Count/byte/path reports.
- CSV, email, or webhook delivery.
- Legal holds that prevent expiry and purge.
- Explicit rules for whether client-modified timestamps affect retention.

Archival must not silently undermine the instance-wide storage-backend policy.
A dedicated prefix and S3 lifecycle/storage class is preferable to exposing a
second user-selectable backend.

### 4.2 Upload approval workflow

Support a controlled path from submission to publication:

```text
upload -> scan -> pending review -> approved and published
                              \-> rejected and retained/deleted by policy
```

Uploaders should not be able to approve, share, overwrite, rename, or delete a
pending submission. Reviewers should receive notifications and have explicit
approve/reject permissions. Every transition needs an audit event and comment
or reason field.

### 4.3 WebDAV `LOCK` and `UNLOCK`

FileMonk currently returns `501 Not Implemented` for these methods. Add
exclusive write-lock leases for applications that require WebDAV locking.

Locks should:

- Be scoped to the authenticated account and resource.
- Have bounded expiry and refresh.
- Survive requests and work across multiple FileMonk instances.
- Live in PostgreSQL rather than process memory.
- Be removed or rewritten correctly on delete and move.
- Interact correctly with `If`, ETag, overwrite, and trash semantics.

### 4.4 OIDC claim mapping and lifecycle

Allow verified IdP claims to map accounts to teams and instance capabilities.
Use stable issuer plus subject as identity. Email is profile data, not the
primary authorization key.

Include:

- Allowlisted claim names and values.
- Explicit mapping precedence.
- Removal or suspension behavior when claims disappear.
- A documented distinction between OIDC and local credentials.
- A way to disable local password login for OIDC-managed accounts.
- Safe handling of account deprovisioning and existing PATs.

### 4.5 KMS envelope encryption

FileMonk seals SMTP and storage credentials using a keyring held outside the
database. Add optional AWS KMS envelope encryption and a rotation workflow.

Goals:

- Compromise of PostgreSQL alone cannot decrypt credentials.
- Old decrypt-only keys support online rotation.
- Rewrap credentials without changing the underlying secrets.
- Audit rotations without logging key material.
- Fail startup/readiness when required key material is unavailable.

S3 may move from SSE-S3 to SSE-KMS only when a compliance or access-control
requirement justifies the additional IAM, recovery, cost, and operational
complexity.

### 4.6 High availability

Run multiple instances against one PostgreSQL and one object store after
validating:

- Upload and finalization leases.
- Background-job leases and takeover behavior.
- Password/session/token races.
- WebDAV move/copy/delete serialization.
- Cache invalidation for settings and storage configuration.
- Shutdown during upload, scan, webhook, mail, and audit processing.
- Readiness and load-balancer draining.

The shared database and object store, plus existing leases, provide a useful
foundation. HA still requires deliberate fault-injection and concurrency tests.

---

## 5. Conditional protocol expansion: SFTP

Add SFTP only for a concrete partner or automation requirement. It would make
FileMonk a broader file-transfer service and carries a significant
network and cryptographic operations burden.

Required shape:

- SFTP only, with no shell, arbitrary SSH commands, agent forwarding, or port
  forwarding.
- SSH public keys or certificates rather than passwords.
- The existing projects, roles, quotas, storage, retention, and audit model.
- Per-account/project protocol controls.
- A separate hostname and network load balancer.
- Strict source-CIDR allowlists and connection/rate limits.
- Managed, backed-up host keys with a rotation procedure.
- Modern fixed cipher/KEX/MAC policy.
- Transfer logs and metrics consistent with HTTP and WebDAV.

Raw SFTP cannot traverse the existing proxied Cloudflare HTTP endpoint, so it
needs separate infrastructure and firewall policy. FTPS should not be added
unless a legacy client explicitly requires it.

---

## 6. Features deliberately deferred or avoided

- **FTP/FTPS.** Passive-port, TLS, firewall, and legacy-protocol complexity
  for little benefit.
- **Per-user virtual storage backends.** Conflicts with the instance-wide
  backend model and makes retention, recovery, and policy harder to reason
  about.
- **Arbitrary command actions and unrestricted plugins.** Creates RCE, secret
  leakage, and SSRF risks. Implement bounded typed actions instead.
- **WOPI and online office collaboration.** Outside FileMonk's focused
  file-sharing scope.
- **Application-level GeoIP and broad IP allowlists.** Cloudflare Zone
  Lockdown, the ALB security groups, and edge controls are better enforcement
  points for the current deployment. Resource-specific share CIDRs remain
  useful.
- **FIPS and post-quantum modes.** Only when a concrete regulatory or customer
  requirement justifies the build, interoperability, and operations burden.
- **A general event template language.** Begin with versioned payloads
  and fixed actions. Expand only from demonstrated use cases.

---

## 7. Recommended sequence

1. Malware/DLP scanning and quarantine
2. MFA/passkeys and recovery
3. Scoped personal access tokens and service accounts
4. Transactional outbox plus notifications/signed webhooks
5. Email-authenticated external shares
6. Share governance
7. External audit forwarding
8. Granular instance-administrator roles
9. Retention archive/reporting and approval workflows
10. WebDAV locking, OIDC claim mapping, KMS, and HA as operational needs mature
11. SFTP only after a concrete integration requirement

This order improves the security of existing FileMonk workflows before adding
new protocols or turning the service into a general-purpose automation engine.
