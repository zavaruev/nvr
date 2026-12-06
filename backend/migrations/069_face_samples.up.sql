-- Датасет лиц: несколько сэмплов на человека вместо одного вектора.
--
-- Один вектор в known_faces не передаёт разнообразие ракурсов и освещения:
-- на живом парке усреднённый центроид узнаёт хуже, чем максимум косинуса
-- по нескольким принятым кадрам. Поэтому сэмплы лежат отдельной таблицей,
-- а старый вектор остаётся репрезентативным для старых путей (appearances)
-- и запасным вариантом, когда у лица ещё нет ни одного сэмпла.
-- Карточка человека хранит и «небиометрические» поля: обращение к
-- человеку и привязку к Telegram. Раньше они жили в identity-сервисе,
-- из-за чего один и тот же человек описывался в двух местах и обращение
-- могло остаться пустым при смене профиля.
ALTER TABLE known_faces
    ADD COLUMN IF NOT EXISTS honorific VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS telegram_chat_ids TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS tts_voice VARCHAR(128) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS face_samples (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    face_id      UUID NOT NULL REFERENCES known_faces(id) ON DELETE CASCADE,
    embedding    REAL[] NOT NULL,
    photo_path   VARCHAR(512) NOT NULL,
    thumb_path   VARCHAR(512) NOT NULL DEFAULT '',
    det_score    DOUBLE PRECISION NOT NULL DEFAULT 0,
    face_size    INTEGER NOT NULL DEFAULT 0,
    blur_score   DOUBLE PRECISION NOT NULL DEFAULT 0,
    brightness   DOUBLE PRECISION NOT NULL DEFAULT 0,
    -- Откуда кадр пришёл: enrollment, arrival, event — для отладки датасета.
    source       VARCHAR(64) NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Список сэмплов человека читается на каждую карточку; без индекса
-- при десятках тысяч кадров запрос превращался бы в полный перебор.
CREATE INDEX IF NOT EXISTS idx_face_samples_face_id ON face_samples (face_id);
