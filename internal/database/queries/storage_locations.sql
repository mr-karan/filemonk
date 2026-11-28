-- name: ListStorageLocations :many
SELECT * FROM storage_locations ORDER BY created_at, name;

-- name: GetStorageLocationByID :one
SELECT * FROM storage_locations WHERE id = $1;

-- name: GetActiveStorageLocationByType :one
SELECT * FROM storage_locations WHERE type = $1 AND state = 'active';

-- name: CountStorageLocations :one
SELECT COUNT(*) FROM storage_locations;

-- name: CreateStorageLocation :one
INSERT INTO storage_locations (
    id, name, type, endpoint, public_endpoint, bucket, root, region,
    addressing, credential_mode, state, created_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING *;

-- name: UpdateStorageLocation :one
UPDATE storage_locations SET
    name = $2, type = $3, endpoint = $4, public_endpoint = $5,
    bucket = $6, root = $7, region = $8, addressing = $9,
    credential_mode = $10, state = $11, updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: StorageLocationHoldsData :one
-- trash-exempt: Trashed files still have objects on their configured storage backend.
SELECT EXISTS (
    SELECT 1 FROM files f
    JOIN folders fo ON fo.id = f.folder_id
    JOIN projects p ON p.id = fo.project_id
    WHERE p.storage_backend = $1
) OR EXISTS (
    SELECT 1 FROM incomplete_uploads iu
    JOIN projects p ON p.id = iu.project_id
    WHERE p.storage_backend = $1
) OR EXISTS (
    SELECT 1 FROM pending_object_deletions
    WHERE storage_backend = ($1::storage_backend)::text
);

-- name: StorageBackendHasProjects :one
SELECT EXISTS (SELECT 1 FROM projects WHERE storage_backend = $1);

-- name: GetStorageCredential :one
SELECT * FROM storage_credentials WHERE location_id = $1;

-- name: HasStorageCredential :one
SELECT EXISTS (SELECT 1 FROM storage_credentials WHERE location_id = $1);

-- name: UpsertStorageCredential :exec
INSERT INTO storage_credentials (
    location_id, format_version, key_id, nonce, ciphertext, updated_by
)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (location_id) DO UPDATE SET
    format_version = EXCLUDED.format_version,
    key_id = EXCLUDED.key_id,
    nonce = EXCLUDED.nonce,
    ciphertext = EXCLUDED.ciphertext,
    updated_by = EXCLUDED.updated_by,
    updated_at = NOW();

-- name: UpdateStorageCredentialEnvelope :one
UPDATE storage_credentials
SET format_version = $2, key_id = $3, nonce = $4, ciphertext = $5, updated_at = NOW()
WHERE location_id = $1
RETURNING location_id;

-- name: DeleteStorageCredential :one
DELETE FROM storage_credentials WHERE location_id = $1 RETURNING location_id;

-- name: SetStorageLocationCredentialMode :one
UPDATE storage_locations SET credential_mode = $2, updated_at = NOW()
WHERE id = $1
RETURNING id;
