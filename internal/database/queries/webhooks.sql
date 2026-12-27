-- name: CreateFileEvent :exec
-- The only place that decides whether anything needs the event.
INSERT INTO file_events (id, project_id, type, resource_id, path, from_path, size_bytes, revision_id, expires_at, actor_id, actor_name)
SELECT sqlc.arg(id)::uuid, sqlc.arg(project_id)::uuid, sqlc.arg(type)::text, sqlc.arg(resource_id)::uuid, sqlc.arg(path)::text,
       sqlc.narg(from_path)::text, sqlc.narg(size_bytes)::bigint, sqlc.narg(revision_id)::uuid, sqlc.narg(expires_at)::timestamptz,
       sqlc.narg(actor_id)::uuid, sqlc.narg(actor_name)::text
WHERE EXISTS (
    SELECT 1 FROM webhook_endpoints e
    WHERE e.project_id = sqlc.arg(project_id) AND e.enabled AND e.paused_at IS NULL
      AND sqlc.arg(type)::text = ANY(e.event_types)
);

-- name: CountWebhookEndpoints :one
SELECT COUNT(*) FROM webhook_endpoints WHERE project_id = $1;

-- name: CreateWebhookEndpoint :one
INSERT INTO webhook_endpoints (id, project_id, url, event_types, format_version, key_id, nonce, ciphertext)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ListWebhookEndpoints :many
SELECT * FROM webhook_endpoints WHERE project_id = $1 ORDER BY created_at, id;

-- name: LockWebhookEndpoint :one
SELECT * FROM webhook_endpoints WHERE id = $1 AND project_id = $2 FOR UPDATE;

-- name: WebhookEndpointExists :one
SELECT EXISTS (SELECT 1 FROM webhook_endpoints WHERE id = $1 AND project_id = $2);

-- name: UpdateWebhookEndpoint :one
-- A restart clears what the endpoint failed at before and drops older events.
UPDATE webhook_endpoints
SET url = sqlc.arg(url), event_types = sqlc.arg(event_types), enabled = sqlc.arg(enabled),
    active_since = CASE WHEN sqlc.arg(restart)::boolean THEN clock_timestamp() ELSE active_since END,
    paused_at = CASE WHEN sqlc.arg(restart) THEN NULL ELSE paused_at END,
    failures = CASE WHEN sqlc.arg(reset_backoff)::boolean THEN 0 ELSE failures END,
    failing_since = CASE WHEN sqlc.arg(reset_backoff) THEN NULL ELSE failing_since END,
    retry_at = CASE WHEN sqlc.arg(reset_backoff) THEN NULL ELSE retry_at END,
    updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: DeleteWebhookEndpoint :exec
DELETE FROM webhook_endpoints WHERE id = $1;

-- name: SetWebhookSecret :one
UPDATE webhook_endpoints
SET format_version = $2, key_id = $3, nonce = $4, ciphertext = $5, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: ListWebhookSecretsToReseal :many
SELECT id, format_version, key_id, nonce, ciphertext FROM webhook_endpoints WHERE key_id <> $1 ORDER BY id;

-- name: ReplaceWebhookSecretEnvelope :exec
-- A secret replaced since it was read wins over the re-sealed old one.
UPDATE webhook_endpoints
SET format_version = sqlc.arg(format_version), key_id = sqlc.arg(key_id), nonce = sqlc.arg(nonce), ciphertext = sqlc.arg(ciphertext)
WHERE id = sqlc.arg(id) AND nonce = sqlc.arg(old_nonce) AND ciphertext = sqlc.arg(old_ciphertext);

-- name: CancelWebhookDeliveries :exec
UPDATE webhook_deliveries
SET status = 'not_sent', reason = sqlc.arg(reason)::text, next_attempt_at = NULL
WHERE endpoint_id = sqlc.arg(endpoint_id) AND status = 'waiting';

-- name: CancelAllWebhookDeliveries :exec
UPDATE webhook_deliveries
SET status = 'not_sent', reason = sqlc.arg(reason)::text, next_attempt_at = NULL
WHERE status = 'waiting';

-- name: SkipQueuedFileEvents :exec
UPDATE file_events SET webhooks_queued = TRUE WHERE NOT webhooks_queued;

-- name: PauseFailingWebhookEndpoints :many
UPDATE webhook_endpoints
SET paused_at = now()
WHERE enabled AND paused_at IS NULL AND failing_since <= now() - sqlc.arg(after)::interval
RETURNING id;

-- name: ListUnqueuedFileEvents :many
SELECT id, project_id FROM file_events WHERE NOT webhooks_queued ORDER BY created_at, id LIMIT $1;

-- name: LockWebhookEndpointsForQueueing :many
SELECT id FROM webhook_endpoints
WHERE project_id = ANY(sqlc.arg(project_ids)::uuid[]) AND enabled AND paused_at IS NULL
ORDER BY id FOR SHARE;

-- name: QueueWebhookDeliveries :exec
WITH events AS (
    SELECT * FROM file_events WHERE id = ANY(sqlc.arg(event_ids)::uuid[])
), marked AS (
    UPDATE file_events SET webhooks_queued = TRUE WHERE id = ANY(sqlc.arg(event_ids)::uuid[])
), waiting AS (
    SELECT endpoint_id, COUNT(*) AS total FROM webhook_deliveries
    WHERE status = 'waiting' AND endpoint_id = ANY(sqlc.arg(endpoint_ids)::uuid[])
    GROUP BY endpoint_id
), matches AS (
    SELECT e.id AS endpoint_id, ev.id AS event_id, ev.created_at,
           COALESCE(w.total, 0) + ROW_NUMBER() OVER (PARTITION BY e.id ORDER BY ev.created_at, ev.id) AS place
    FROM webhook_endpoints e
    JOIN events ev ON ev.project_id = e.project_id AND ev.type = ANY(e.event_types) AND ev.created_at >= e.active_since
    LEFT JOIN waiting w ON w.endpoint_id = e.id
    WHERE e.id = ANY(sqlc.arg(endpoint_ids)::uuid[])
), queued AS (
    INSERT INTO webhook_deliveries (id, endpoint_id, event_id, status, first_due_at, next_attempt_at, created_at)
    SELECT gen_random_uuid(), endpoint_id, event_id, 'waiting', created_at, created_at, created_at
    FROM matches WHERE place <= sqlc.arg(max_waiting)::bigint
    ON CONFLICT (event_id, endpoint_id) DO NOTHING
)
INSERT INTO webhook_deliveries (id, endpoint_id, status, reason, skipped_count, skipped_on, first_due_at, created_at)
SELECT gen_random_uuid(), endpoint_id, 'not_sent', sqlc.arg(full_reason)::text, COUNT(*), CURRENT_DATE, MAX(created_at), MAX(created_at)
FROM matches WHERE place > sqlc.arg(max_waiting)::bigint
GROUP BY endpoint_id
ON CONFLICT (endpoint_id, skipped_on) WHERE skipped_on IS NOT NULL
DO UPDATE SET skipped_count = webhook_deliveries.skipped_count + EXCLUDED.skipped_count, created_at = EXCLUDED.created_at;

-- name: ListDueWebhookEndpoints :many
SELECT e.id FROM webhook_endpoints e
WHERE e.enabled AND e.paused_at IS NULL AND (e.retry_at IS NULL OR e.retry_at <= now())
  AND EXISTS (
      SELECT 1 FROM webhook_deliveries d
      WHERE d.endpoint_id = e.id AND d.status = 'waiting' AND d.next_attempt_at <= now()
  )
ORDER BY random();

-- name: LockWebhookEndpointByID :execrows
SELECT 1 FROM webhook_endpoints WHERE id = $1 FOR UPDATE;

-- name: ExpireWebhookDeliveries :exec
UPDATE webhook_deliveries
SET status = CASE WHEN attempts > 0 THEN 'failed' ELSE 'not_sent' END,
    reason = CASE WHEN attempts > 0 AND reason IS NOT NULL THEN reason ELSE sqlc.arg(reason)::text END,
    next_attempt_at = NULL
WHERE endpoint_id = sqlc.arg(endpoint_id) AND status = 'waiting' AND first_due_at <= now() - sqlc.arg(max_age)::interval;

-- name: ClaimWebhookDelivery :one
-- Counts the attempt before the request. If the process dies, the delivery is
-- due again after the claim runs out.
WITH due AS (
    SELECT COALESCE(
        (SELECT d.id FROM webhook_deliveries d
         WHERE d.endpoint_id = sqlc.arg(endpoint_id) AND d.status = 'waiting' AND (d.attempts > 0) = sqlc.arg(prefer_retry)::boolean
           AND d.next_attempt_at <= now() AND d.first_due_at > now() - sqlc.arg(max_age)::interval
         ORDER BY d.next_attempt_at LIMIT 1),
        (SELECT d.id FROM webhook_deliveries d
         WHERE d.endpoint_id = sqlc.arg(endpoint_id) AND d.status = 'waiting' AND (d.attempts > 0) = NOT sqlc.arg(prefer_retry)
           AND d.next_attempt_at <= now() AND d.first_due_at > now() - sqlc.arg(max_age)::interval
         ORDER BY d.next_attempt_at LIMIT 1)
    ) AS id
)
UPDATE webhook_deliveries d
SET attempts = d.attempts + 1, last_attempt_at = clock_timestamp(), next_attempt_at = clock_timestamp() + sqlc.arg(claim)::interval
FROM due, webhook_endpoints e, file_events ev, projects p
WHERE d.id = due.id AND d.status = 'waiting'
  AND e.id = d.endpoint_id AND e.enabled AND e.paused_at IS NULL AND (e.retry_at IS NULL OR e.retry_at <= now())
  AND ev.id = d.event_id AND p.id = e.project_id
RETURNING d.id, d.attempts, e.id AS endpoint_id, e.url, e.failures, e.format_version, e.key_id, e.nonce, e.ciphertext,
          p.slug AS project_slug, sqlc.embed(ev);

-- name: ClearWebhookEndpointFailures :exec
UPDATE webhook_endpoints SET failures = 0, failing_since = NULL, retry_at = NULL
WHERE id = $1 AND (failures > 0 OR failing_since IS NOT NULL OR retry_at IS NOT NULL);

-- name: RecordWebhookEndpointFailure :exec
UPDATE webhook_endpoints
SET failures = failures + 1, failing_since = COALESCE(failing_since, now()), retry_at = now() + sqlc.arg(wait)::interval
WHERE id = sqlc.arg(id) AND enabled AND paused_at IS NULL;

-- name: RecordWebhookDelivered :exec
UPDATE webhook_deliveries
SET status = 'delivered', reason = NULL, response_status = $3, next_attempt_at = NULL
WHERE id = $1 AND attempts = $2;

-- name: RecordWebhookDeliveryFailure :exec
UPDATE webhook_deliveries
SET status = CASE WHEN sqlc.arg(final)::boolean THEN 'failed' ELSE 'waiting' END,
    reason = sqlc.arg(reason)::text, response_status = sqlc.narg(response_status),
    next_attempt_at = CASE WHEN sqlc.arg(final) THEN NULL ELSE now() + sqlc.arg(wait)::interval END
WHERE id = sqlc.arg(id) AND attempts = sqlc.arg(attempts) AND status = 'waiting';

-- name: CountWebhookDeliveries :one
SELECT COUNT(*) FROM webhook_deliveries WHERE endpoint_id = $1;

-- name: ListWebhookDeliveries :many
SELECT d.id, d.event_id, d.status, d.reason, d.response_status, d.attempts, d.skipped_count,
       d.created_at, d.last_attempt_at, d.next_attempt_at, ev.type AS event_type, ev.path
FROM webhook_deliveries d LEFT JOIN file_events ev ON ev.id = d.event_id
WHERE d.endpoint_id = $1
ORDER BY d.created_at DESC, d.id
LIMIT $2 OFFSET $3;

-- name: CountWaitingWebhookDeliveries :one
SELECT COUNT(*) FROM webhook_deliveries WHERE endpoint_id = $1 AND status = 'waiting';

-- name: LockWebhookDelivery :one
SELECT d.status, ev.type AS event_type, ev.path
FROM webhook_deliveries d JOIN file_events ev ON ev.id = d.event_id
WHERE d.id = $1 AND d.endpoint_id = $2 FOR UPDATE OF d;

-- name: RetryWebhookDelivery :exec
UPDATE webhook_deliveries
SET status = 'waiting', reason = NULL, response_status = NULL, attempts = 0,
    first_due_at = clock_timestamp(), next_attempt_at = clock_timestamp()
WHERE id = $1;

-- name: SkipWebhookEndpointWait :exec
UPDATE webhook_endpoints SET retry_at = NULL WHERE id = $1;

-- name: DeleteOldWebhookDeliveries :execrows
DELETE FROM webhook_deliveries
WHERE status <> 'waiting' AND created_at < now() - sqlc.arg(max_age)::interval;

-- name: DeleteHandledFileEvents :execrows
DELETE FROM file_events ev
WHERE ev.webhooks_queued AND NOT EXISTS (SELECT 1 FROM webhook_deliveries d WHERE d.event_id = ev.id);
