ALTER TABLE users ADD COLUMN oidc_issuer text;

ALTER TABLE users DROP CONSTRAINT users_oidc_provider_oidc_subject_key;

CREATE UNIQUE INDEX users_oidc_issuer_subject_key
    ON users (oidc_issuer, oidc_subject) WHERE oidc_issuer IS NOT NULL;

-- Rows linked before the issuer was recorded. Upgraded on next sign-in.
CREATE UNIQUE INDEX users_oidc_legacy_provider_subject_key
    ON users (oidc_provider, oidc_subject)
    WHERE oidc_issuer IS NULL AND oidc_provider IS NOT NULL;
