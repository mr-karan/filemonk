-- Every user has a personal workspace: 10,000 more projects.
SET session_replication_role = replica;
INSERT INTO projects(id,name,slug,owner_id,personal_owner_id) SELECT md5('pw'||i)::uuid,'My files','my-files~'||md5('u'||i)::uuid,md5('u'||i)::uuid,md5('u'||i)::uuid FROM generate_series(1,10000) i;
INSERT INTO personal_workspace_history SELECT md5('pw'||i)::uuid FROM generate_series(1,10000) i;
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('pwr'||i)::uuid,md5('pw'||i)::uuid,NULL,'','/',md5('u'||i)::uuid FROM generate_series(1,10000) i;
SET session_replication_role = origin;
ANALYZE projects; ANALYZE folders; ANALYZE personal_workspace_history;
