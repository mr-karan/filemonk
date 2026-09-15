-- Withdraw folder rename and delete from the share scope.
--
-- Role grants go first: dropping the scope rows while a share role still held
-- the permission would leave rows the scope trigger rejects on any later
-- rewrite. Custom share roles lose the permission too, for the same reason.

DELETE FROM rbac_role_permissions rrp
USING rbac_roles rr, rbac_permissions rp
WHERE rrp.role_id = rr.id
  AND rrp.permission_id = rp.id
  AND rr.scope = 'share'
  AND rp.slug IN ('folder.rename', 'folder.delete');

DELETE FROM rbac_permission_scopes rps
USING rbac_permissions rp
WHERE rps.permission_id = rp.id
  AND rps.scope = 'share'
  AND rp.slug IN ('folder.rename', 'folder.delete');
