-- Groups become teams: they own projects, they grant access to projects, and
-- they carry the limits a project inherits.
--
-- Until now a group was only a subject on a share grant — a way to name several
-- people at once — and had no relationship to a project at all. Everything
-- below is recorded in docs/design/config-and-ownership.md, "Ownership: groups
-- are teams"; the two corrections that came out of the review are repeated here
-- because they are the parts someone will otherwise "fix" back.

-- One authoritative team per project, plus who made it.
--
-- owner_group_id is RESTRICT, not CASCADE and not SET NULL: deleting a team
-- that still owns projects has to be a decision, taken by transferring them
-- first. A many-to-many table (below) models *access*; ownership is single
-- because with two identical rows there is no answer to which team supplies
-- policy or is accountable for the bytes.
--
-- created_by_user_id is attribution and nothing else, so it is SET NULL: a
-- departing employee must not be undeletable because they once made a project.
ALTER TABLE projects
    ADD COLUMN owner_group_id     UUID REFERENCES groups(id) ON DELETE RESTRICT,
    ADD COLUMN created_by_user_id UUID REFERENCES users(id)  ON DELETE SET NULL;

-- owner_id is the closest thing the old schema had to "who made this", so it is
-- the best available answer for rows that predate the column.
UPDATE projects SET created_by_user_id = owner_id;

CREATE INDEX idx_projects_owner_group ON projects(owner_group_id);

-- Additional teams that can reach a project without owning it. CASCADE, because
-- losing a team is losing access, not losing the project.
CREATE TABLE team_project_access (
    group_id   UUID NOT NULL REFERENCES groups(id)   ON DELETE CASCADE,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    role       user_role NOT NULL DEFAULT 'editor',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (group_id, project_id)
);

CREATE INDEX idx_team_project_access_project ON team_project_access(project_id);

COMMENT ON TABLE team_project_access IS
    'Teams that can reach a project without owning it. A caller''s project role is the strongest of their project_members row and their teams'' rows here — share grants are deliberately not part of that; see internal/repository/member.go.';

-- Limits a team hands down to the projects it owns or reaches.
--
-- NULL means "this team says nothing", which is not the same as unlimited: a
-- team with nothing set leaves the decision to the next tier. Resolution runs
-- project override → team → instance setting → built-in default, and where a
-- project is reachable through two teams that disagree, the *most restrictive*
-- wins. The first draft said most permissive; that was inverted because a
-- permissive-wins rule makes every quota escapable by being added to a second
-- group, which is not a limit.
ALTER TABLE groups
    ADD COLUMN storage_quota_bytes BIGINT,
    ADD COLUMN max_file_size_bytes BIGINT,
    ADD COLUMN default_ttl_days    INTEGER;

-- A negative or zero limit is not a stricter limit, it is an outage: nothing
-- could ever be uploaded and the reason would be invisible.
ALTER TABLE groups
    ADD CONSTRAINT groups_storage_quota_bytes_positive
        CHECK (storage_quota_bytes IS NULL OR storage_quota_bytes > 0),
    ADD CONSTRAINT groups_max_file_size_bytes_positive
        CHECK (max_file_size_bytes IS NULL OR max_file_size_bytes > 0),
    ADD CONSTRAINT groups_default_ttl_days_positive
        CHECK (default_ttl_days IS NULL OR default_ttl_days > 0);

-- One group to start from, holding everyone and owning nothing, so an
-- administrator has something to grant access with before they have designed a
-- team structure. No limits are set on it: unlimited until somebody decides
-- otherwise, because a quota nobody asked for looks like a bug to whoever hits
-- it first.
--
-- groups.created_by is NOT NULL, so this needs an existing account to attribute
-- the group to. A database with no users yet is a fresh install, where there is
-- also nobody to put in the group; it gets nothing, and an administrator makes
-- their own teams.
DO $$
DECLARE
    creator UUID;
    everyone UUID;
BEGIN
    SELECT id INTO creator FROM users
    ORDER BY is_admin DESC, created_at ASC
    LIMIT 1;

    IF creator IS NULL THEN
        RETURN;
    END IF;

    INSERT INTO groups (name, description, created_by)
    VALUES ('Everyone', 'Everybody with an account on this instance.', creator)
    ON CONFLICT (name) DO NOTHING
    RETURNING id INTO everyone;

    IF everyone IS NULL THEN
        RETURN;
    END IF;

    INSERT INTO group_members (group_id, user_id)
    SELECT everyone, id FROM users
    ON CONFLICT DO NOTHING;
END $$;
