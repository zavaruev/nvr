-- Голосовые отпечатки: «кто сказал» для распознанной речи.
--
-- Зачем. Распознавание речи (этап 1) отвечает, ЧТО сказали; отпечаток
-- голоса — КТО сказал. У справочника голосов та же роль, что у справочника
-- лиц: вектор эталона сравнивается с вектором фразы по косинусу, и
-- совпадение даёт имя и привязанного пользователя — по нему работают
-- условия сценария «Пользователи» и порог похожести.
--
-- Вектор события речи хранится рядом с событием (audio_events), а не
-- только в metadata: он нужен, чтобы записать эталон из уже случившейся
-- фразы («это сказал himik»), не пересчитывая её заново.
CREATE TABLE IF NOT EXISTS voice_prints (
    id         uuid        PRIMARY KEY,
    name       text        NOT NULL,
    -- Владелец голоса: необязателен, как у лиц и номеров.
    user_id    uuid        REFERENCES users(id) ON DELETE SET NULL,
    -- Вектор говорящего (CAM++; 192 числа), нормированный к единице.
    embedding  real[]      NOT NULL,
    -- Имя модели: векторы разных моделей несравнимы, и это видно в записи.
    model      text        NOT NULL DEFAULT '',
    enabled    boolean     NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE audio_events
    ADD COLUMN IF NOT EXISTS speaker_embedding real[];
