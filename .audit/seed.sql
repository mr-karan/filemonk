-- Synthetic "large install". Rows only: seeded files have no stored bytes.
SET session_replication_role = replica;  -- skip triggers/FKs for speed
SET synchronous_commit = off;
SELECT setseed(0.42);
INSERT INTO users(id,email,name,password_hash,last_sign_in_at)
SELECT md5('u'||i)::uuid,'user'||i||'@example.com','User '||i,'x',now()-random()*interval '90 days' FROM generate_series(1,10000) i;
INSERT INTO groups(id,name,created_by) SELECT md5('g'||i)::uuid,'Team '||i,md5('u1')::uuid FROM generate_series(1,200) i;
INSERT INTO group_members SELECT md5('g'||(1+(i*7+k*13)%200))::uuid, md5('u'||i)::uuid FROM generate_series(1,10000) i, generate_series(1,4) k ON CONFLICT DO NOTHING;
INSERT INTO projects(id,name,slug,owner_id,created_at)
SELECT md5('p'||i)::uuid, CASE i WHEN 1 THEN 'Huge' WHEN 2 THEN 'Flat' ELSE 'Project '||i END, CASE i WHEN 1 THEN 'huge' WHEN 2 THEN 'flat' ELSE 'project-'||i END,
 CASE WHEN i<=2 THEN (SELECT id FROM users WHERE email='alex@example.com') ELSE md5('u'||(1+i%10000))::uuid END, now()-random()*interval '700 days' FROM generate_series(1,2000) i;
INSERT INTO project_members(project_id,user_id,role_id)
SELECT DISTINCT ON (p,u) p,u,r FROM (SELECT md5('p'||(1+(i*31+k*97)%2000))::uuid p, md5('u'||i)::uuid u,(SELECT id FROM rbac_roles WHERE scope='project' AND slug='editor') r FROM generate_series(1,10000) i, generate_series(1,5) k) s WHERE r IS NOT NULL;
INSERT INTO project_members(project_id,user_id,role_id)
SELECT md5('p'||i)::uuid,(SELECT id FROM users WHERE email='sam@example.com'),(SELECT id FROM rbac_roles WHERE scope='project' ORDER BY (slug='editor') DESC, rank DESC LIMIT 1) FROM generate_series(1,60) i ON CONFLICT DO NOTHING;
INSERT INTO team_project_access(group_id,project_id,role_id)
SELECT DISTINCT md5('g'||(1+(i*3+k*17)%200))::uuid, md5('p'||i)::uuid,(SELECT id FROM rbac_roles WHERE scope='project' ORDER BY rank LIMIT 1) FROM generate_series(1,2000) i, generate_series(1,2) k ON CONFLICT DO NOTHING;
-- roots
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('r'||i)::uuid,md5('p'||i)::uuid,NULL,'','/',md5('u1')::uuid FROM generate_series(1,2000) i;
-- huge: 20 x 20 x 50 tree = 20,420 folders
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('h'||a)::uuid,md5('p1')::uuid,md5('r1')::uuid,'dept-'||a,'/dept-'||a,md5('u1')::uuid FROM generate_series(1,20) a;
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('h'||a||'/'||b)::uuid,md5('p1')::uuid,md5('h'||a)::uuid,'team-'||b,'/dept-'||a||'/team-'||b,md5('u1')::uuid FROM generate_series(1,20) a,generate_series(1,20) b;
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('h'||a||'/'||b||'/'||c)::uuid,md5('p1')::uuid,md5('h'||a||'/'||b)::uuid,'case-'||c,'/dept-'||a||'/team-'||b||'/case-'||c,md5('u1')::uuid FROM generate_series(1,20) a,generate_series(1,20) b,generate_series(1,50) c;
-- small projects: 10 folders each
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) SELECT md5('s'||i||'/'||a)::uuid,md5('p'||i)::uuid,md5('r'||i)::uuid,'folder-'||a,'/folder-'||a,md5('u1')::uuid FROM generate_series(3,2000) i,generate_series(1,10) a;
-- files: huge 500k (25/leaf), flat 20k in root, small 20/folder = 400k
INSERT INTO files(id,folder_id,name,size_bytes,mime_type,storage_key,checksum_sha256,uploaded_by,created_at,updated_at,content_created_at)
SELECT md5(k)::uuid,fid,nm,(random()*5e6)::bigint,(ARRAY['application/pdf','image/png','text/plain','application/zip','video/mp4'])[1+n%5],'seed/'||k,md5(k)||md5(k||'x'),md5('u'||(1+n%10000))::uuid,t,t,t FROM (
 SELECT 'hf'||a||'/'||b||'/'||c||'/'||d k, md5('h'||a||'/'||b||'/'||c)::uuid fid,(ARRAY['report','invoice','photo','archive','clip'])[1+d%5]||'-'||a||b||c||d||(ARRAY['.pdf','.png','.txt','.zip','.mp4'])[1+d%5] nm, a*977+b*131+c*17+d n, now()-random()*interval '700 days' t
 FROM generate_series(1,20) a,generate_series(1,20) b,generate_series(1,50) c,generate_series(1,25) d
 UNION ALL SELECT 'ff'||d, md5('r2')::uuid,'scan-'||lpad(d::text,6,'0')||'.pdf', d, now()-random()*interval '700 days' FROM generate_series(1,20000) d
 UNION ALL SELECT 'sf'||i||'/'||a||'/'||d, md5('s'||i||'/'||a)::uuid,'doc-'||i||'-'||a||'-'||d||'.pdf', i*7+a*3+d, now()-random()*interval '700 days' FROM generate_series(3,2000) i,generate_series(1,10) a,generate_series(1,20) d) q;
INSERT INTO file_revisions(id,file_id,project_id,revision_number,name,storage_key,storage_backend,size_bytes,mime_type,checksum_sha256,uploaded_by,created_at)
SELECT md5('v'||f.id)::uuid,f.id,fo.project_id,1,f.name,'seedrev/'||f.id,'local',f.size_bytes/2,f.mime_type,f.checksum_sha256,f.uploaded_by,f.created_at-interval '1 day' FROM files f JOIN folders fo ON fo.id=f.folder_id WHERE random()<0.2;
UPDATE files SET revision_number=2 WHERE id IN (SELECT file_id FROM file_revisions);
UPDATE files SET deleted_at=now()-random()*interval '20 days' WHERE random()<0.02;
INSERT INTO share_grants(project_id,resource_type,resource_id,subject_type,subject_id,created_by,role_id)
SELECT md5('p'||i)::uuid,'folder',md5('s'||i||'/'||a)::uuid,'user',CASE WHEN a=1 THEN (SELECT id FROM users WHERE email='sam@example.com') ELSE md5('u'||(i*5+a))::uuid END,md5('u1')::uuid,(SELECT id FROM rbac_roles WHERE scope='share' ORDER BY rank LIMIT 1) FROM generate_series(100,1900) i,generate_series(1,3) a;
INSERT INTO share_links(token,resource_type,resource_id,created_by,project_id,allow_upload,created_at)
SELECT 'seedtoken'||i||'x','folder',md5('s'||(3+i%1998)||'/1')::uuid,md5('u1')::uuid,md5('p'||(3+i%1998))::uuid,i%10=0,now()-random()*interval '300 days' FROM generate_series(1,5000) i;
INSERT INTO share_links(token,resource_type,resource_id,created_by,project_id) VALUES('seedflat','folder',md5('r2')::uuid,md5('u1')::uuid,md5('p2')::uuid),('seedhugedept','folder',md5('h1')::uuid,md5('u1')::uuid,md5('p1')::uuid);
INSERT INTO audit_logs(project_id,project_label,user_id,actor_label,action,resource_type,resource_id,ip_address,user_agent,metadata,created_at)
SELECT md5('p'||p)::uuid,CASE p WHEN 1 THEN 'Huge' WHEN 2 THEN 'Flat' ELSE 'Project '||p END,md5('u'||u)::uuid,'user'||u||'@example.com',
(ARRAY['file.download','file.upload','file.delete','folder.create','share.create','auth.login'])[1+i%6],'file',md5('hf1/1/1/'||(1+i%25))::uuid,'10.0.'||i%250||'.'||i%200,'Mozilla/5.0','{"name":"report.pdf"}'::jsonb,now()-(2000000-i)*interval '20 seconds'
FROM (SELECT i,CASE WHEN i%3=0 THEN 1 ELSE 1+(i*7919::bigint)%2000 END p,1+(i*104729::bigint)%10000 u FROM generate_series(1,2000000) i) q;
INSERT INTO refresh_tokens(user_id,token_hash,expires_at,family_id,created_at) SELECT md5('u'||(1+i%10000))::uuid,'h'||i,now()+interval '3 days',gen_random_uuid(),now()-interval '2 days' FROM generate_series(1,200000) i;
SET session_replication_role = origin;
UPDATE projects SET storage_notified=false;
VACUUM ANALYZE;
