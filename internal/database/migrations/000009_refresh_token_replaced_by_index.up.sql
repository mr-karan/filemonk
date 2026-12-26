-- Deleting a refresh token clears replaced_by on the token before it. Without
-- this index PostgreSQL reads the whole table for every deleted row.
CREATE INDEX idx_refresh_tokens_replaced_by
    ON refresh_tokens (replaced_by) WHERE replaced_by IS NOT NULL;
