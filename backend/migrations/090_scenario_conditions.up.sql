-- Гибкие условия сценария: камера, цвет машины, время суток.
--
-- Правила охраны используются и как сценарии («белая машина с номером
-- *217 приезжает днём → открыть ворота»), поэтому к условию по номеру
-- добавлены остальные признаки события, которые видит детектор.
--
-- camera_ids — камеры, с которых берётся событие. Пусто — с любой.
-- colors — цвет объекта из детекции (white, black, grey, ...). Пусто — любой.
-- weekdays — дни недели, 0 = воскресенье … 6 = суббота. Пусто — все дни.
-- time_from/time_to — окно суток «HH:MM»; пусто — круглосуточно; окно через
-- полночь (22:00 → 06:00) — штатный случай, как у расписания охраны.
ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS camera_ids uuid[] NOT NULL DEFAULT '{}';

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS colors text[] NOT NULL DEFAULT '{}';

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS weekdays integer[] NOT NULL DEFAULT '{}';

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS time_from text NOT NULL DEFAULT '';

ALTER TABLE security_rules
    ADD COLUMN IF NOT EXISTS time_to text NOT NULL DEFAULT '';

COMMENT ON COLUMN security_rules.camera_ids IS
    'Камеры сценария; пусто — с любой камеры';
COMMENT ON COLUMN security_rules.colors IS
    'Цвет объекта (color из детекции); пусто — любой';
COMMENT ON COLUMN security_rules.weekdays IS
    'Дни недели сценария, 0 = воскресенье; пусто — все дни';
COMMENT ON COLUMN security_rules.time_from IS
    'Начало окна суток «HH:MM»; пусто — круглосуточно';
COMMENT ON COLUMN security_rules.time_to IS
    'Конец окна суток «HH:MM»; пусто — круглосуточно';
