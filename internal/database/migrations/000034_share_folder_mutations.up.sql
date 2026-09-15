-- Let a share-scoped role rename and delete folders inside the share.
--
-- The share editor could already create folders, and rename and delete files,
-- but not rename or delete a folder — including one it had just created. The
-- permissions were never registered for the share scope, so no role, built-in
-- or custom, could hold them.
--
-- The grant root stays protected in the handler, not here: whether a folder is
-- the root of a grant depends on the caller, so it is not a property of the
-- role.

INSERT INTO rbac_permission_scopes (permission_id, scope)
SELECT id, 'share' FROM rbac_permissions
WHERE slug IN ('folder.rename', 'folder.delete')
ON CONFLICT (permission_id, scope) DO NOTHING;

INSERT INTO rbac_role_permissions (role_id, permission_id)
SELECT rr.id, rp.id
FROM rbac_roles rr
JOIN rbac_permissions rp ON rp.slug IN ('folder.rename', 'folder.delete')
WHERE rr.slug = 'editor' AND rr.scope = 'share' AND rr.is_builtin
ON CONFLICT (role_id, permission_id) DO NOTHING;
