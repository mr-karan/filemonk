-- The server hashes the token in the address, so existing links keep working.
ALTER TABLE share_links RENAME COLUMN token TO token_hash;
ALTER TABLE share_links RENAME CONSTRAINT share_links_token_key TO share_links_token_hash_key;
UPDATE share_links SET token_hash = encode(sha256(convert_to(token_hash, 'UTF8')), 'hex');
