-- Голосовой датасет человека: несколько эмбеддингов вместо одного усреднённого.
--
-- Раньше голос человека жил в speaker-id одним усреднённым .npy на профиль.
-- Среднее смывает разницу между микрофоном камеры, телефоном и кухней, а
-- сравнение максимума по отдельным сэмплам устойчивее -- тот же вывод, что
-- уже сделан для лиц в 069_face_samples.
--
-- Храним ТОЛЬКО эмбеддинги: аудио -- это разговоры соседей и домочадцев,
-- и держать его в базе незачем. Клип понадобится диаризации -- тогда и
-- решим отдельно, где и сколько его хранить.
CREATE TABLE IF NOT EXISTS voice_samples (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    face_id      UUID NOT NULL REFERENCES known_faces(id) ON DELETE CASCADE,
    embedding    REAL[] NOT NULL,
    -- Качество записи: короткий или клипованный сэмпл портит галерею так же,
    -- как смазанный кадр портит лицо, поэтому метрики лежат рядом с вектором.
    duration_sec DOUBLE PRECISION NOT NULL DEFAULT 0,
    peak         INTEGER NOT NULL DEFAULT 0,
    rms          DOUBLE PRECISION NOT NULL DEFAULT 0,
    -- Близость к своему человеку в момент приёмки: по ней видно, насколько
    -- уверенно сэмпл прошёл ворота.
    score        DOUBLE PRECISION NOT NULL DEFAULT 0,
    -- Откуда пришёл сэмпл: enrollment, utterance, arrival -- для отладки.
    source       VARCHAR(64) NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Список сэмплов читается на каждую карточку и на перестройку кэша
-- распознавания; без индекса это полный перебор галереи.
CREATE INDEX IF NOT EXISTS idx_voice_samples_face_id ON voice_samples (face_id);
