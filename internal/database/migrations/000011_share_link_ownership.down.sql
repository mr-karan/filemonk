ALTER TABLE share_links DROP CONSTRAINT share_links_created_by_fkey;
ALTER TABLE share_links ADD CONSTRAINT share_links_created_by_fkey
    FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT;

DROP INDEX IF EXISTS idx_share_links_project;
ALTER TABLE share_links DROP COLUMN project_id;
