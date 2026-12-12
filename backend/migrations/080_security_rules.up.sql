-- Правила охраны: при событии в зоне и активном режиме — выполнить действия.
--
-- Зачем отдельная таблица, а не поля у зоны. У зоны одно правило не описать:
-- ночью нужен человек и запись с озвучкой, днём — только запись, а открытие
-- ворот должно писать другую камеру. Правило — это пара «условие → действия»,
-- и их у зоны может быть несколько.

CREATE TABLE IF NOT EXISTS security_rules (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name           text NOT NULL,
    -- Коды режимов, в которых правило работает. Пусто — во всех, кроме
    -- disarmed (снято с охраны означает «не реагировать»).
    mode_codes     text[] NOT NULL DEFAULT '{}',
    -- Зоны правила. Пусто — любая зона (или событие вне зон).
    zone_ids       uuid[] NOT NULL DEFAULT '{}',
    -- Источник события: detection, acs, external.
    source         text NOT NULL DEFAULT 'detection',
    -- Классы объектов: пусто — любые. Для периметра обычно {person,car}.
    object_classes text[] NOT NULL DEFAULT '{}',
    -- Результат справочника: unknown, known, blocked. Пусто — любой.
    match_types    text[] NOT NULL DEFAULT '{}',
    -- Действия в JSON: record, speak, notify, webhook, ptz.
    actions        jsonb NOT NULL DEFAULT '{}',
    -- Пауза по правилу на камеру: без неё ночью при движении во дворе
    -- озвучка повторялась бы на каждый кадр.
    cooldown_sec   int NOT NULL DEFAULT 60,
    active         boolean NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_security_rules_active
    ON security_rules (active, source);
