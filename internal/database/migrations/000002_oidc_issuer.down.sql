DROP INDEX IF EXISTS users_oidc_legacy_provider_subject_key;
DROP INDEX IF EXISTS users_oidc_issuer_subject_key;

ALTER TABLE users DROP COLUMN IF EXISTS oidc_issuer;

ALTER TABLE users ADD CONSTRAINT users_oidc_provider_oidc_subject_key UNIQUE (oidc_provider, oidc_subject);
