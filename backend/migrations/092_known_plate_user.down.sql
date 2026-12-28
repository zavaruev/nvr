DROP INDEX IF EXISTS idx_known_plates_user;
ALTER TABLE known_plates DROP COLUMN IF EXISTS user_id;
