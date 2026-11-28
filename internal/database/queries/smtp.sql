-- name: GetSMTPConfig :one
SELECT * FROM smtp_config WHERE id = TRUE;

-- name: UpsertSMTPConfig :exec
INSERT INTO smtp_config (
    id, host, port, username, from_address, from_name, tls_mode,
    format_version, key_id, nonce, ciphertext, updated_by, updated_at
) VALUES (TRUE, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
ON CONFLICT (id) DO UPDATE SET
    host = EXCLUDED.host, port = EXCLUDED.port,
    username = EXCLUDED.username, from_address = EXCLUDED.from_address,
    from_name = EXCLUDED.from_name, tls_mode = EXCLUDED.tls_mode,
    format_version = EXCLUDED.format_version, key_id = EXCLUDED.key_id,
    nonce = EXCLUDED.nonce, ciphertext = EXCLUDED.ciphertext,
    updated_by = EXCLUDED.updated_by, updated_at = NOW();

-- name: DeleteSMTPConfig :exec
DELETE FROM smtp_config WHERE id = TRUE;

-- name: ReplaceSMTPPasswordEnvelope :exec
UPDATE smtp_config
SET format_version = sqlc.arg(new_format_version),
    key_id = sqlc.arg(new_key_id),
    nonce = sqlc.arg(new_nonce),
    ciphertext = sqlc.arg(new_ciphertext)
WHERE id = TRUE
  AND key_id = sqlc.arg(old_key_id)
  AND nonce = sqlc.arg(old_nonce)
  AND ciphertext = sqlc.arg(old_ciphertext);
