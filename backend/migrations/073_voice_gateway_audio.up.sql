-- Настройки голосового шлюза лежат рядом с остальными настройками звука:
-- это свойства того же микрофона и динамика камеры, и отдельная таблица
-- заставила бы джойнить её в каждый запрос вкладки «Звук».
--
-- voice_gateway_enabled читает шлюз через интеграционный API: по нему он
-- решает, поднимать ли комнату. voice_gateway_settings хранит только
-- ПЕРЕОПРЕДЕЛЕНИЯ (модель, pause endpoint, followup и т.п.) в виде JSONB:
-- набор ключей принадлежит шлюзу и будет меняться, а типизированная колонка
-- на каждый ключ означала бы миграцию на каждую настройку.
ALTER TABLE audio_settings
    ADD COLUMN IF NOT EXISTS voice_gateway_enabled  BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS voice_gateway_settings JSONB   NOT NULL DEFAULT '{}'::jsonb;
