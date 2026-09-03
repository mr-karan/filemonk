-- Storage locations: where the bytes actually live, described in the database
-- rather than only in the config file.
--
-- Until now a bucket, an endpoint and a pair of static keys were readable only
-- by whoever could see the deployment's environment, and changing any of them
-- meant a redeploy. This table makes them visible and editable from the admin
-- UI without giving up the guarantees that matter.
--
-- The identity of a location — type, endpoint, bucket, root, addressing — is
-- immutable once it holds data. That rule is enforced in the service
-- (internal/service/storageconfig.go), which is where the "does it hold data"
-- question can be asked; a database constraint cannot see the difference
-- between an operator's edit and a legitimate one. The reasoning is recorded in
-- docs/design/config-and-ownership.md: a multipart upload keeps an upload id
-- that only the old bucket knows, the TTL reaper resolves storage per object
-- mid-run, presigned URLs are already handed out, and a settings write reloads
-- only the process that served it. None of that is fixable with a confirmation
-- dialog.

-- Where credentials come from. Deliberately two values and not three:
--
--   external — outside the database entirely. The AWS default chain
--              (environment, IRSA, instance profile), or the static keys in the
--              bootstrap config, which are part of the same deployment
--              environment.
--   stored   — supplied through the UI and encrypted at rest, in
--              storage_credentials.
--
-- Switching is explicit, and switching to external deletes the stored row. What
-- the design rejected was *precedence* — a file credential quietly overriding a
-- database one, leaving a stale secret dormant until someone removes the file
-- and wakes it up. A mode has no shadow: exactly one source is live and the row
-- says which.
CREATE TYPE storage_credential_mode AS ENUM ('external', 'stored');

CREATE TYPE storage_location_state AS ENUM ('active', 'disabled');

CREATE TABLE storage_locations (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    name            VARCHAR(100) NOT NULL UNIQUE,

    -- ── Identity: immutable once the location holds data ──────────────────
    type            storage_backend NOT NULL,
    -- Where this server reaches the store. Empty for local, and for AWS,
    -- where the region resolves its own endpoint.
    endpoint        TEXT NOT NULL DEFAULT '',
    -- Where a browser reaches it, when that differs — a container on a
    -- private network being the usual case. Presigned URLs are signed
    -- against it, so it is part of identity rather than a display detail.
    public_endpoint TEXT NOT NULL DEFAULT '',
    bucket          TEXT NOT NULL DEFAULT '',
    -- Filesystem root for a local location; unused for s3.
    root            TEXT NOT NULL DEFAULT '',
    region          TEXT NOT NULL DEFAULT '',
    -- 'path' is MinIO and most S3-compatible stores; 'virtual' is AWS.
    addressing      TEXT NOT NULL DEFAULT 'virtual'
                    CHECK (addressing IN ('path', 'virtual')),

    -- ── Mutable ───────────────────────────────────────────────────────────
    credential_mode storage_credential_mode NOT NULL DEFAULT 'external',
    state           storage_location_state  NOT NULL DEFAULT 'active',

    created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One active location per backend type, because that is how storage still
-- resolves: a project names a backend type (projects.storage_backend), not a
-- location id. A second active row for the same type would make "which bucket
-- does this project use" ambiguous, and the answer would differ between
-- processes. Moving data between locations is the machinery that would lift
-- this, and it does not exist yet.
CREATE UNIQUE INDEX idx_storage_locations_active_type
    ON storage_locations (type) WHERE state = 'active';

COMMENT ON TABLE storage_locations IS
    'Storage backends as configuration rows. Identity columns are immutable once the location holds a file or an incomplete upload; see internal/service/storageconfig.go.';

-- Credentials live in their own table rather than behind a "secret" flag on a
-- settings row, because classification belongs to code: a caller cannot forget
-- to mark this one, and no generic settings read path can return it by
-- accident.
--
-- Each row is an AES-256-GCM envelope. format_version so the scheme can change
-- without guessing at old rows, key_id so a row encrypted under a retired key
-- is recognised rather than merely failing to open, nonce because GCM must
-- never reuse one, and the location's identity bound as additional
-- authenticated data — so a ciphertext copied onto another location does not
-- decrypt, it fails.
CREATE TABLE storage_credentials (
    location_id    UUID PRIMARY KEY REFERENCES storage_locations(id) ON DELETE CASCADE,
    format_version SMALLINT NOT NULL,
    key_id         TEXT     NOT NULL,
    nonce          BYTEA    NOT NULL,
    ciphertext     BYTEA    NOT NULL,
    updated_by     UUID     REFERENCES users(id) ON DELETE SET NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE storage_credentials IS
    'AES-256-GCM envelopes for storage credentials. The key lives outside PostgreSQL (settings.encryption_key); plaintext never leaves the service.';
