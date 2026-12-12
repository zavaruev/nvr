-- Охрана: зоны, режимы и текущее состояние.
--
-- Зачем отдельные таблицы. До сих пор «что охраняется» задавалось на каждой
-- камере отдельно (детекция включена/выключена), и ответить на вопрос «под
-- охраной ли объект ночью» было негде. Теперь есть зоны (наборы камер и
-- дверей) и режим, который выбирает, какие зоны охраняются сейчас.

CREATE TABLE IF NOT EXISTS security_zones (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name           text NOT NULL,
    -- perimeter: в режиме «периметр» охраняются только такие зоны.
    -- Задача периметра — не дать проникнуть внутрь человеку и транспорту.
    perimeter      boolean NOT NULL DEFAULT false,
    description    text NOT NULL DEFAULT '',
    -- Массивы, а не таблица связей: зон десятки, список меняется редко
    -- и правится целиком из одного экрана.
    camera_ids     uuid[] NOT NULL DEFAULT '{}',
    controller_ids uuid[] NOT NULL DEFAULT '{}',
    active         boolean NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS security_modes (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code        text NOT NULL UNIQUE,
    name        text NOT NULL,
    -- Какие зоны охраняются в этом режиме. Пусто — ничего не охраняется.
    zone_ids    uuid[] NOT NULL DEFAULT '{}',
    -- Какие источники событий считаются тревогой: detection, acs, external.
    sources     text[] NOT NULL DEFAULT '{detection}',
    -- Уровень реакции: silent (только архив), notify (уведомления),
    -- alarm (уведомления + озвучка, требует подтверждения).
    level       text NOT NULL DEFAULT 'notify',
    -- Системные режимы (disarmed/perimeter/full) нельзя удалить и нельзя
    -- переименовать в коде: на них опираются проверки в подсистемах.
    system      boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now()
);

INSERT INTO security_modes (code, name, zone_ids, sources, level, system)
VALUES
    ('disarmed',  'Снято с охраны', '{}', '{}',
     'silent', true),
    ('perimeter', 'Периметр',       '{}', '{detection}',
     'notify', true),
    ('full',      'Полная охрана',  '{}', '{detection,acs,external}',
     'alarm',  true)
ON CONFLICT (code) DO NOTHING;

-- Текущее состояние — одна строка. История переключений лежит в журнале:
-- без неё нельзя ответить на вопрос «кто снял с охраны ночью».
CREATE TABLE IF NOT EXISTS security_state (
    id          integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    mode_code   text NOT NULL DEFAULT 'disarmed',
    changed_at  timestamptz NOT NULL DEFAULT now(),
    -- user:<id>, schedule, mqtt, ha, api:<источник>
    changed_by  text NOT NULL DEFAULT 'system',
    reason      text NOT NULL DEFAULT ''
);

INSERT INTO security_state (id, mode_code) VALUES (1, 'disarmed')
ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS security_mode_log (
    id          bigserial PRIMARY KEY,
    mode_code   text NOT NULL,
    previous    text NOT NULL DEFAULT '',
    changed_by  text NOT NULL DEFAULT 'system',
    reason      text NOT NULL DEFAULT '',
    changed_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_security_mode_log_at
    ON security_mode_log (changed_at DESC);
