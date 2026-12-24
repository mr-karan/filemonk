ALTER TABLE users ADD COLUMN email_notifications boolean NOT NULL DEFAULT true;
ALTER TABLE personal_access_tokens ADD COLUMN expiry_notified boolean NOT NULL DEFAULT false;

-- NULL lets the first scan establish a baseline for projects already in use.
ALTER TABLE projects ADD COLUMN storage_notified boolean;
ALTER TABLE projects ALTER COLUMN storage_notified SET DEFAULT false;

CREATE TABLE file_drop_notifications (
    link_id uuid PRIMARY KEY REFERENCES share_links(id) ON DELETE CASCADE,
    file_count bigint NOT NULL,
    file_ids uuid[] NOT NULL,
    last_upload_at timestamptz NOT NULL,
    notified_at timestamptz
);

CREATE VIEW mail_recipients AS
SELECT u.id, u.email, u.is_admin, u.email_notifications
FROM users u JOIN user_account_status s ON s.user_id = u.id
WHERE s.status = 'active' AND NOT u.is_service_account;
