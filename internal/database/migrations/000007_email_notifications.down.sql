DROP VIEW mail_recipients;
DROP TABLE file_drop_notifications;
ALTER TABLE projects DROP COLUMN storage_notified;
ALTER TABLE personal_access_tokens DROP COLUMN expiry_notified;
ALTER TABLE users DROP COLUMN email_notifications;
