DROP INDEX IF EXISTS idx_face_samples_face_id;
DROP TABLE IF EXISTS face_samples;
-- Столбцы карточки удаляем тоже: иначе down-миграция оставляет след,
-- и повторный up уже не создаёт их заново.
ALTER TABLE known_faces
    DROP COLUMN IF EXISTS honorific,
    DROP COLUMN IF EXISTS telegram_chat_ids,
    DROP COLUMN IF EXISTS tts_voice;
