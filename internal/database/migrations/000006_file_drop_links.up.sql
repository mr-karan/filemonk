-- File-drop links: a share link that accepts uploads instead of only
-- serving downloads. This is the pattern a team uses to collect files from
-- people who have no account — the most-missed capability when moving from
-- Nextcloud.
--
-- Only meaningful for a folder link: uploads need somewhere to land.
ALTER TABLE share_links ADD COLUMN allow_upload BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN share_links.allow_upload IS
    'Folder links only: anonymous visitors may upload into the linked folder.';
