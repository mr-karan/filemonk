-- Rolling this back discards any deletions still waiting out their grace
-- period. Those objects are already unreferenced, so they become orphans the
-- reconciler cannot see — it walks rows, and their rows are gone.
DROP TABLE IF EXISTS pending_object_deletions;
