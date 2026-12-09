ALTER TABLE users ADD COLUMN deactivated_at timestamptz;

-- Retire pre-upgrade invite links for accounts that already joined (see User.HasJoined).
UPDATE user_invites AS invite
SET expires_at = NOW()
FROM users AS account
WHERE invite.user_id = account.id
    AND invite.purpose = 'invite'
    AND invite.redeemed_at IS NULL
    AND invite.expires_at > NOW()
    AND (account.password_hash <> '' OR account.oidc_provider IS NOT NULL OR account.last_sign_in_at IS NOT NULL);

ALTER TABLE projects
    ADD COLUMN personal_owner_id uuid,
    ADD COLUMN personal_retired_at timestamptz,
    ADD CONSTRAINT personal_workspace_shape CHECK (
        (personal_owner_id IS NULL AND personal_retired_at IS NULL)
        OR (personal_owner_id IS NOT NULL AND personal_owner_id = owner_id
            AND name = 'My files' AND slug = 'my-files~' || owner_id::text
            AND owner_group_id IS NULL AND storage_quota_bytes IS NULL)
    );

CREATE UNIQUE INDEX projects_personal_owner ON projects (personal_owner_id)
    WHERE personal_owner_id IS NOT NULL;

-- Keep the privacy classification when retention removes the project, including
-- for audit events written asynchronously after that removal.
CREATE TABLE personal_workspace_history (
    project_id uuid PRIMARY KEY
);

CREATE VIEW personal_workspace_status AS
SELECT p.id AS project_id, p.personal_retired_at AS retired_at,
       (u.deactivated_at IS NOT NULL AND p.personal_retired_at IS NULL)::boolean AS frozen,
       (u.deactivated_at IS NULL AND u.deleted_at IS NULL AND p.personal_retired_at IS NULL)::boolean AS available
FROM projects p JOIN users u ON u.id = p.personal_owner_id;

CREATE OR REPLACE VIEW user_project_bindings AS
SELECT p.owner_id AS user_id, p.id AS project_id, rr.id AS role_id
FROM projects p JOIN rbac_roles rr ON rr.scope = 'project' AND rr.slug = 'admin'
WHERE NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = p.id AND NOT s.available)
UNION ALL
SELECT pm.user_id, pm.project_id, pm.role_id
FROM project_members pm JOIN projects p ON p.id = pm.project_id WHERE p.personal_owner_id IS NULL
UNION ALL
SELECT gm.user_id, tpa.project_id, tpa.role_id
FROM team_project_access tpa JOIN group_members gm ON gm.group_id = tpa.group_id
JOIN projects p ON p.id = tpa.project_id WHERE p.personal_owner_id IS NULL;

CREATE OR REPLACE VIEW user_grant_bindings AS
SELECT sg.subject_id AS user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg WHERE sg.subject_type = 'user'
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = sg.project_id AND NOT s.available)
UNION ALL
SELECT gm.user_id, sg.project_id, sg.resource_type, sg.resource_id, sg.role_id
FROM share_grants sg JOIN group_members gm ON gm.group_id = sg.subject_id
WHERE sg.subject_type = 'group'
  AND NOT EXISTS (SELECT 1 FROM personal_workspace_status s WHERE s.project_id = sg.project_id AND NOT s.available);

CREATE OR REPLACE FUNCTION project_limits(target_project uuid)
RETURNS TABLE (storage_quota_bytes bigint, max_file_size_bytes bigint, default_ttl_days integer)
LANGUAGE sql STABLE
AS $$
    SELECT CASE WHEN p.personal_owner_id IS NOT NULL THEN
               NULLIF((SELECT value::bigint FROM settings WHERE key = 'personal_quota_bytes'), 0)
           ELSE COALESCE(p.storage_quota_bytes, team.storage_quota_bytes) END,
           CASE WHEN p.personal_owner_id IS NULL THEN team.max_file_size_bytes END,
           CASE WHEN p.personal_owner_id IS NOT NULL THEN
               COALESCE((SELECT value::integer FROM settings WHERE key = 'personal_default_ttl_days'), 0)
           ELSE team.default_ttl_days END
    FROM projects p
    LEFT JOIN LATERAL (
        SELECT MIN(g.storage_quota_bytes) AS storage_quota_bytes,
               MIN(g.max_file_size_bytes) AS max_file_size_bytes,
               MIN(g.default_ttl_days) AS default_ttl_days
        FROM groups g
        WHERE g.id = p.owner_group_id
           OR g.id IN (SELECT tpa.group_id FROM team_project_access tpa WHERE tpa.project_id = p.id)
    ) team ON p.personal_owner_id IS NULL
    WHERE p.id = target_project
$$;
