-- Dropping storage_credentials destroys the only copy of any credential that
-- was supplied through the UI: the ciphertext is here and nowhere else. A
-- location left in 'stored' mode has nothing to fall back on afterwards, so
-- rolling this back means re-entering those credentials in the config file.
DROP TABLE IF EXISTS storage_credentials;
DROP TABLE IF EXISTS storage_locations;

DROP TYPE IF EXISTS storage_location_state;
DROP TYPE IF EXISTS storage_credential_mode;
