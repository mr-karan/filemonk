DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE deleted_at IS NOT NULL) THEN
        RAISE EXCEPTION
            'cannot remove users.deleted_at while deleted account rows exist';
    END IF;
END
$$;

DROP INDEX IF EXISTS idx_users_active_email;
ALTER TABLE users DROP COLUMN deleted_at;
