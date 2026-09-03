-- Deliberately irreversible: removing durable labels would make historical
-- audit records unreadable after their referenced project or actor is deleted.
SELECT 1;
