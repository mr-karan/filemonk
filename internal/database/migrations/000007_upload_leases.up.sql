-- A resumable upload is mutated by one request at a time.
--
-- Compare-and-swap on offset_bytes protects the row but not the object store:
-- two PATCH requests resuming from the same offset both write their bytes to
-- storage before either reaches the swap. For a multipart upload the part
-- number is derived from the offset, so both write the *same* part and the
-- store keeps whichever landed last — which need not be the one whose ETag and
-- checksum the winning swap recorded. The session then either fails to
-- complete or completes with a checksum that does not describe its own bytes.
--
-- The lease serializes the whole chunk — storage write included — instead of
-- just the row update. It is held in a column rather than an advisory lock so
-- that no database connection is tied up for the duration of a large upload,
-- and it expires so that a server that dies mid-chunk does not strand the
-- session forever.
ALTER TABLE incomplete_uploads
    ADD COLUMN lease_token      UUID,
    ADD COLUMN lease_expires_at TIMESTAMPTZ;

-- Finalization is a sequence of steps across two systems, and it used to be
-- treated as one. The offset was advanced to size_bytes before the object was
-- completed and the file row written, so a failure in either left the session
-- at a terminal offset with no object and no row: the client could not resume,
-- because there was nothing left to send.
--
-- The state makes that visible. 'uploading' accepts chunks; 'finalizing' is
-- entered only once every byte is in storage and is what a recovery pass looks
-- for.
ALTER TABLE incomplete_uploads
    ADD COLUMN status TEXT NOT NULL DEFAULT 'uploading'
        CHECK (status IN ('uploading', 'finalizing'));

CREATE INDEX idx_incomplete_uploads_status ON incomplete_uploads (status)
    WHERE status = 'finalizing';
