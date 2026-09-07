-- Lock acquisition is not upload progress. In particular, checking an expired
-- session must not refresh its timestamp before the expiry check under lease.
DROP TRIGGER update_incomplete_uploads_updated_at ON incomplete_uploads;
CREATE TRIGGER update_incomplete_uploads_updated_at
BEFORE UPDATE OF offset_bytes, checksum_state, status ON incomplete_uploads
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();
