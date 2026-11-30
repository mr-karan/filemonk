DROP INDEX IF EXISTS users_oidc_legacy_provider_subject_key;
DROP INDEX IF EXISTS users_oidc_issuer_subject_key;

-- Version 2 allows one (provider, subject) pair under two issuers. Version 1
-- does not, so keep the most recently updated link and clear the others
-- before the old constraint comes back. Those accounts relink on their next
-- SSO sign-in.
UPDATE users SET oidc_provider = NULL, oidc_subject = NULL
WHERE id IN (
    SELECT id FROM (
        SELECT id, row_number() OVER (
            PARTITION BY oidc_provider, oidc_subject ORDER BY updated_at DESC, id
        ) AS rank
        FROM users
        WHERE oidc_provider IS NOT NULL AND oidc_subject IS NOT NULL
    ) ranked
    WHERE rank > 1
);

ALTER TABLE users DROP COLUMN IF EXISTS oidc_issuer;

ALTER TABLE users ADD CONSTRAINT users_oidc_provider_oidc_subject_key UNIQUE (oidc_provider, oidc_subject);
