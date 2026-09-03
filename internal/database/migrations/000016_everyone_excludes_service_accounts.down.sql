-- Put service accounts back in the Everyone team, which is what 000015 left
-- behind. Restoring the previous state means restoring the divergence; that is
-- what rolling this back means.
INSERT INTO group_members (group_id, user_id)
SELECT g.id, u.id
FROM groups g, users u
WHERE g.name = 'Everyone'
  AND u.is_service_account = TRUE
ON CONFLICT DO NOTHING;
