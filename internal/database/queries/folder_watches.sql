-- name: LockWatcher :exec
-- One change at a time to the watches of a person. Uploads by that person take a
-- weaker lock on the same row and do not wait.
SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE;

-- name: ListFolderWatches :many
-- trash-exempt: The caller hides the name of a folder in the trash, and the person can still stop watching it.
SELECT w.include_subfolders, w.created_at, fo.id AS folder_id, fo.name, fo.path,
       (fo.deleted_at IS NOT NULL)::boolean AS trashed,
       p.id AS project_id, p.name AS project_name, p.slug AS project_slug
FROM folder_watches w
JOIN folders fo ON fo.id = w.folder_id
JOIN projects p ON p.id = w.project_id
WHERE w.user_id = $1
ORDER BY lower(p.name), p.id, lower(fo.path), fo.id;

-- name: ListWatchedFolderIDs :many
SELECT folder_id::uuid FROM folder_watches WHERE user_id = $1 AND folder_id IS NOT NULL;

-- name: SetFolderWatchScope :execrows
UPDATE folder_watches SET include_subfolders = sqlc.arg(include_subfolders) WHERE user_id = sqlc.arg(user_id) AND folder_id = sqlc.arg(folder_id)::uuid;

-- name: CreateFolderWatch :exec
-- The new watch joins the email that the person's other watches in the project wait for.
INSERT INTO folder_watches (id, user_id, project_id, folder_id, include_subfolders, notified_at, attempts, next_attempt_at)
SELECT sqlc.arg(id)::uuid, sqlc.arg(user_id)::uuid, sqlc.arg(project_id)::uuid, sqlc.arg(folder_id)::uuid,
       sqlc.arg(include_subfolders)::boolean, max(w.notified_at), COALESCE(max(w.attempts), 0), max(w.next_attempt_at)
FROM folder_watches w WHERE w.user_id = sqlc.arg(user_id) AND w.project_id = sqlc.arg(project_id);

-- name: StopFolderWatch :execrows
UPDATE folder_watches SET folder_id = NULL, attempts = 0, next_attempt_at = NULL
WHERE user_id = sqlc.arg(user_id) AND folder_id = sqlc.arg(folder_id)::uuid;

-- name: DeleteReplacedFolderWatches :exec
DELETE FROM folder_watches WHERE user_id = $1 AND project_id = $2 AND folder_id IS NULL;

-- name: DeleteStoppedFolderWatches :exec
DELETE FROM folder_watches
WHERE folder_id IS NULL AND (notified_at IS NULL OR notified_at <= now() - interval '1 hour');

-- name: DueFolderWatchEmails :many
-- Returns the people and projects whose email can go out now. Watches without new
-- files move on, so that a file that is only moved or restored later is not new.
-- Doing that every 10 minutes keeps an idle run free of writes.
WITH new_files AS MATERIALIZED (
    SELECT w.user_id, w.project_id, min(f.content_created_at) AS oldest, max(f.content_created_at) AS newest
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id AND fo.deleted_at IS NULL
    JOIN folder_watches w ON w.project_id = fo.project_id AND w.user_id <> f.uploaded_by AND w.seen_until < f.content_created_at
    JOIN folders wf ON wf.id = w.folder_id AND wf.deleted_at IS NULL
    WHERE f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > now())
      -- Both bounds use idx_files_reconciliation_order.
      AND f.content_created_at >= now() - interval '6 hours'
      AND f.content_created_at > (SELECT min(seen_until) FROM folder_watches WHERE folder_id IS NOT NULL)
      AND (fo.id = wf.id OR (w.include_subfolders AND path_within(fo.path, wf.path)))
    GROUP BY w.user_id, w.project_id
), idle AS (
    UPDATE folder_watches w
    SET seen_until = greatest(w.seen_until, now() - interval '5 minutes'), attempts = 0, next_attempt_at = NULL
    WHERE w.folder_id IS NOT NULL AND (w.seen_until < now() - interval '15 minutes' OR w.attempts > 0)
      AND NOT EXISTS (SELECT 1 FROM new_files n WHERE n.user_id = w.user_id AND n.project_id = w.project_id)
)
SELECT w.user_id, w.project_id, max(w.attempts)::integer AS attempts
FROM new_files n JOIN folder_watches w ON w.user_id = n.user_id AND w.project_id = n.project_id
WHERE w.folder_id IS NOT NULL
GROUP BY w.user_id, w.project_id, n.oldest, n.newest
HAVING COALESCE(max(w.notified_at) <= now() - interval '1 hour', true)
   AND CASE WHEN max(w.attempts) > 0
            THEN max(w.next_attempt_at) <= now() AND n.oldest <= now() - interval '5 minutes'
            ELSE n.newest <= now() - interval '10 minutes' OR n.oldest <= now() - interval '1 hour' END
ORDER BY n.oldest;

-- name: ClaimFolderWatchEmail :many
-- Five attempts take about three hours. An upload can take a moment to be saved, so
-- the last five minutes wait for the next email.
UPDATE folder_watches SET attempts = attempts + 1,
    next_attempt_at = now() + CASE attempts WHEN 0 THEN interval '5 minutes' WHEN 1 THEN interval '15 minutes'
                                            WHEN 2 THEN interval '45 minutes' ELSE interval '2 hours' END
WHERE user_id = $1 AND project_id = $2 AND folder_id IS NOT NULL AND attempts = $3
  AND (next_attempt_at IS NULL OR next_attempt_at <= now())
  AND (notified_at IS NULL OR notified_at <= now() - interval '1 hour')
RETURNING folder_id::uuid AS folder_id, (now() - interval '5 minutes')::timestamptz AS cutoff,
    (SELECT p.slug FROM projects p WHERE p.id = folder_watches.project_id)::text AS project_slug;

-- name: SettleFolderWatchEmail :exec
UPDATE folder_watches SET seen_until = greatest(seen_until, sqlc.arg(cutoff)::timestamptz), attempts = 0, next_attempt_at = NULL,
    notified_at = CASE WHEN sqlc.arg(sent)::boolean THEN now() ELSE notified_at END
WHERE user_id = sqlc.arg(user_id) AND project_id = sqlc.arg(project_id);

-- name: FolderWatchRecipient :one
SELECT email, is_admin FROM mail_recipients WHERE id = $1 AND email_notifications;

-- name: ListNewWatchedFiles :many
-- Counts a file once, under the closest watched folder, and names ten files per folder.
WITH matched AS (
    SELECT DISTINCT ON (f.id) f.id, f.name, f.content_created_at, wf.id AS watched_id
    FROM files f
    JOIN folders fo ON fo.id = f.folder_id AND fo.deleted_at IS NULL
    JOIN folder_watches w ON w.project_id = fo.project_id AND w.user_id <> f.uploaded_by AND w.seen_until < f.content_created_at
    JOIN folders wf ON wf.id = w.folder_id AND wf.deleted_at IS NULL
    WHERE w.user_id = sqlc.arg(user_id) AND w.project_id = sqlc.arg(project_id) AND wf.id = ANY(sqlc.arg(folder_ids)::uuid[])
      AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > now())
      AND f.content_created_at >= now() - interval '6 hours' AND f.content_created_at <= sqlc.arg(cutoff)
      AND (fo.id = wf.id OR (w.include_subfolders AND path_within(fo.path, wf.path)))
    ORDER BY f.id, length(wf.path) DESC
), numbered AS (
    SELECT *, row_number() OVER (PARTITION BY watched_id ORDER BY content_created_at, id) AS position FROM matched
)
SELECT wf.id AS folder_id, wf.name AS folder, p.name AS project, count(*) AS file_count,
       (array_agg(n.name ORDER BY n.position) FILTER (WHERE n.position <= 10))::text[] AS names
FROM numbered n JOIN folders wf ON wf.id = n.watched_id AND wf.deleted_at IS NULL JOIN projects p ON p.id = wf.project_id
GROUP BY wf.id, p.id
ORDER BY lower(wf.path), wf.id;
