-- Take service accounts out of the Everyone team.
--
-- Two paths created that team and they disagreed. The DO block in 000015 put
-- *every* row in users into it; ensureEveryoneGroup in cmd/server/admin.go
-- excludes service accounts. So whether a bot could reach every team-owned
-- project depended on whether the instance was migrated or bootstrapped with
-- -create-admin, which is not a thing anyone chose.
--
-- The Go rule is the right one. "Everybody with an account on this instance"
-- describes people; a service account is a credential a person created for a
-- script, and putting it in the default team silently grants that script
-- whatever the team is granted, for as long as it exists. Access for a bot
-- should be something someone decided.
--
-- Written as a correction rather than an edit to 000015 because that migration
-- has already run. A fresh install applies both and converges on the same
-- membership as an instance that only applies this one.
DELETE FROM group_members gm
USING groups g, users u
WHERE gm.group_id = g.id
  AND gm.user_id = u.id
  AND g.name = 'Everyone'
  AND u.is_service_account = TRUE;
