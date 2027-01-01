DROP INDEX IF EXISTS idx_known_faces_user;
ALTER TABLE known_faces DROP COLUMN IF EXISTS user_id;
