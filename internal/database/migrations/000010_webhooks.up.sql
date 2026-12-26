CREATE TABLE webhook_endpoints (
    id uuid PRIMARY KEY,
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    url text NOT NULL,
    event_types text[] NOT NULL CHECK (cardinality(event_types) > 0),
    enabled boolean NOT NULL DEFAULT true,
    -- Events from before this moment are never sent to the endpoint.
    active_since timestamptz NOT NULL DEFAULT clock_timestamp(),
    paused_at timestamptz,
    failures integer NOT NULL DEFAULT 0,
    failing_since timestamptz,
    retry_at timestamptz,
    format_version integer NOT NULL,
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    ciphertext bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_webhook_endpoints_project ON webhook_endpoints (project_id, created_at);

CREATE TABLE file_events (
    id uuid PRIMARY KEY,
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    type text NOT NULL,
    resource_id uuid NOT NULL,
    path text NOT NULL,
    from_path text,
    size_bytes bigint,
    revision_id uuid,
    expires_at timestamptz,
    -- No reference: the event outlives the account.
    actor_id uuid,
    actor_name text,
    webhooks_queued boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX idx_file_events_project ON file_events (project_id);
CREATE INDEX idx_file_events_unqueued ON file_events (created_at, id) WHERE NOT webhooks_queued;

CREATE TABLE webhook_deliveries (
    id uuid PRIMARY KEY,
    endpoint_id uuid NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    -- NULL on the daily line that counts the events a full queue left out.
    event_id uuid REFERENCES file_events(id) ON DELETE CASCADE,
    status text NOT NULL CHECK (status IN ('waiting', 'delivered', 'failed', 'not_sent')),
    reason text,
    response_status integer,
    attempts integer NOT NULL DEFAULT 0,
    first_due_at timestamptz NOT NULL,
    next_attempt_at timestamptz,
    last_attempt_at timestamptz,
    skipped_count integer NOT NULL DEFAULT 0,
    skipped_on date,
    created_at timestamptz NOT NULL,
    UNIQUE (event_id, endpoint_id),
    CHECK ((event_id IS NULL) = (skipped_on IS NOT NULL)),
    CHECK (status <> 'waiting' OR next_attempt_at IS NOT NULL)
);
CREATE UNIQUE INDEX idx_webhook_deliveries_skipped ON webhook_deliveries (endpoint_id, skipped_on) WHERE skipped_on IS NOT NULL;
CREATE INDEX idx_webhook_deliveries_waiting ON webhook_deliveries (endpoint_id, (attempts > 0), next_attempt_at) WHERE status = 'waiting';
CREATE INDEX idx_webhook_deliveries_history ON webhook_deliveries (endpoint_id, created_at DESC, id);

INSERT INTO rbac_permissions (slug, display_name, description)
VALUES ('webhook.manage', 'Manage webhooks', 'Send file and folder changes to other systems.');

INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'project' FROM rbac_permissions WHERE slug = 'webhook.manage';

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr CROSS JOIN rbac_permissions rp
WHERE rr.scope = 'project' AND rr.slug = 'admin' AND rp.slug = 'webhook.manage';
