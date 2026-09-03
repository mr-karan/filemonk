-- A share link is anonymous access to something inside a project, and until
-- now nothing in the schema said so. resource_id is polymorphic — a file or a
-- folder — so no foreign key can be expressed on it, and deleting a project
-- left its links behind: invisible to the project listing (which joined
-- through the very resources the cascade had just removed), unresolvable by
-- the revoke handler, and still holding a RESTRICT reference to their creator.
-- The result was a live token nobody could see, nobody could revoke, and which
-- silently blocked deleting the account that made it.
--
-- project_id is the half of that relationship which is not polymorphic, so it
-- can carry a real foreign key. With it, a link cannot outlive its project,
-- and a link whose file or folder is gone is still findable by the project it
-- belonged to.
ALTER TABLE share_links ADD COLUMN project_id UUID REFERENCES projects(id) ON DELETE CASCADE;

UPDATE share_links sl SET project_id = fo.project_id
FROM folders fo
WHERE sl.resource_type = 'folder' AND sl.resource_id = fo.id;

UPDATE share_links sl SET project_id = fo.project_id
FROM files f
JOIN folders fo ON fo.id = f.folder_id
WHERE sl.resource_type = 'file' AND sl.resource_id = f.id;

-- Rows left without a project are the orphans this migration exists to stop
-- being created. Their resource is already gone, so they cannot be served,
-- listed or revoked: there is nothing here to preserve.
DELETE FROM share_links WHERE project_id IS NULL;

ALTER TABLE share_links ALTER COLUMN project_id SET NOT NULL;

CREATE INDEX idx_share_links_project ON share_links(project_id, created_at DESC);

-- created_by was ON DELETE RESTRICT, which let a single forgotten link block
-- an administrator from deleting a departing employee — with an opaque 500 and
-- no way to find the offending row.
--
-- CASCADE rather than SET NULL: a share link is a live grant of anonymous
-- access that a named person is answerable for. When that account is removed,
-- the grant it made should stop working rather than carry on with nobody
-- accountable for it. Nothing is lost that cannot be remade — the file itself
-- is untouched, and anyone who can still reach it can mint a new link.
ALTER TABLE share_links DROP CONSTRAINT share_links_created_by_fkey;
ALTER TABLE share_links ADD CONSTRAINT share_links_created_by_fkey
    FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE;
