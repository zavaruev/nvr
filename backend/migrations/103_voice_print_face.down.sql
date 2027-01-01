DROP INDEX IF EXISTS idx_voice_prints_face_id;
ALTER TABLE voice_prints DROP COLUMN IF EXISTS face_id;
