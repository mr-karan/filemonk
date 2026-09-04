-- Persistent cursors let the reconciler cover the full file table over
-- successive bounded runs instead of repeatedly checking only the newest rows.
CREATE TABLE reconciliation_cursors (
    name TEXT PRIMARY KEY,
    last_created_at TIMESTAMPTZ,
    last_id UUID,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((last_created_at IS NULL) = (last_id IS NULL))
);

CREATE INDEX idx_files_reconciliation_order
    ON files (created_at, id)
    WHERE deleted_at IS NULL;
