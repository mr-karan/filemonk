-- A hash cannot be turned back into a token. The older server compares the
-- column with the address as it is, so an active row would accept its own hash.
UPDATE share_links SET is_active = FALSE;
ALTER TABLE share_links RENAME CONSTRAINT share_links_token_hash_key TO share_links_token_key;
ALTER TABLE share_links RENAME COLUMN token_hash TO token;
