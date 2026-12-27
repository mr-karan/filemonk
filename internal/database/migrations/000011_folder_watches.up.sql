CREATE TABLE folder_watches (
    id uuid PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- NULL once the person stops watching or the folder is deleted for good. The
    -- row then only remembers the last email, and is removed an hour after it.
    folder_id uuid REFERENCES folders(id) ON DELETE SET NULL,
    include_subfolders boolean NOT NULL,
    -- Files that arrived up to this moment are never in an email.
    seen_until timestamptz NOT NULL DEFAULT clock_timestamp(),
    -- One email covers all watches of a person in a project, so these three have
    -- the same value on each of those rows.
    notified_at timestamptz,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (folder_id, user_id),
    CHECK ((attempts = 0) = (next_attempt_at IS NULL))
);
CREATE INDEX idx_folder_watches_user_project ON folder_watches (user_id, project_id);
