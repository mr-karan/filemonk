-- Audit rows keep human-readable labels so they remain useful after their
-- project or actor is deleted. Older call sites sometimes supplied only the
-- foreign key; preserve the names while those references still exist.
UPDATE audit_logs AS a
SET project_label = p.name
FROM projects AS p
WHERE a.project_id = p.id
  AND (a.project_label IS NULL OR a.project_label = '');

UPDATE audit_logs AS a
SET actor_label = u.email
FROM users AS u
WHERE a.user_id = u.id
  AND (a.actor_label IS NULL OR a.actor_label = '');
