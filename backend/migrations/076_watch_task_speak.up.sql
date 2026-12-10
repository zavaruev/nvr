-- Озвучка по сценарию: фраза, которая звучит на динамике камеры при
-- срабатывании задачи наблюдения.
--
-- Пустая строка означает «не озвучивать»: у большинства задач звук не
-- нужен, и отдельный флаг пришлось бы держать ради того же смысла.
ALTER TABLE watch_tasks
    ADD COLUMN IF NOT EXISTS speak_text  text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS speak_voice text NOT NULL DEFAULT '';
