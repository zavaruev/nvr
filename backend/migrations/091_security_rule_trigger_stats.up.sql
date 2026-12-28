-- Статистика срабатываний сценария: сколько раз и когда в последний раз.
--
-- На странице «Сценарии» оператору нужно видеть, живой ли сценарий: «белая
-- машина 217 → открыть ворота» может не срабатывать месяцами, и без счётчика
-- нельзя отличить «нет таких машин» от «условие задано с ошибкой». В
-- «Наблюдении» для этого уже есть triggered_count и last_triggered_at, здесь —
-- то же самое для правил, плюс краткая подробность последнего срабатывания
-- (камера и что именно распознали), чтобы не открывать журнал ради вопроса
-- «на что оно вообще сработало».
--
-- triggered_count — счётчик срабатываний; сбрасывать его при правке правила
-- не нужно: число отвечает на вопрос «сколько раз сценарий работал», а не
-- «сколько раз работала текущая редакция условия».
-- last_triggered_at — время последнего срабатывания (по часам сервера).
-- last_trigger_detail — «Камера · номер/подробность» последнего срабатывания.
ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS triggered_count integer NOT NULL DEFAULT 0;

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS last_triggered_at timestamptz;

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS last_trigger_detail text NOT NULL DEFAULT '';

COMMENT ON COLUMN security_rules.triggered_count IS
    'Сколько раз правило срабатывало';
COMMENT ON COLUMN security_rules.last_triggered_at IS
    'Время последнего срабатывания правила';
COMMENT ON COLUMN security_rules.last_trigger_detail IS
    'Краткая подробность последнего срабатывания: камера и что распознали';
