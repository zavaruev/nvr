-- Внешние сигналы охраны: источники и журнал принятых сигналов.
--
-- Зачем отдельная таблица источников. Приём сигнала из чужой системы —
-- это входная дверь: подпись должна проверяться по секрету конкретного
-- источника, а не по одному общему паролю. Секрет у каждого свой, и его
-- отзыв не ломает остальные интеграции.

CREATE TABLE IF NOT EXISTS trigger_sources (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Код источника попадает в URL: /api/v1/hooks/{code}.
    code         text NOT NULL UNIQUE,
    name         text NOT NULL,
    -- Секрет для HMAC-SHA256. Пустой секрет означает «приём запрещён»:
    -- источник заведён, но сигналы от него не принимаются.
    secret       text NOT NULL DEFAULT '',
    -- Разрешённые ключи сигналов (gate_open, fence_1). Пусто — любой.
    keys         text[] NOT NULL DEFAULT '{}',
    -- Какие камеры писать по этому сигналу.
    camera_ids   uuid[] NOT NULL DEFAULT '{}',
    pre_sec      int NOT NULL DEFAULT 5,
    post_sec     int NOT NULL DEFAULT 30,
    active       boolean NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_at      timestamptz,
    count        bigint NOT NULL DEFAULT 0
);

-- Журнал принятых сигналов. Нужен и для идемпотентности: реле может
-- отправить один и тот же сигнал дважды, и второе событие в архиве было бы
-- ложным.
CREATE TABLE IF NOT EXISTS trigger_events (
    id          bigserial PRIMARY KEY,
    source      text NOT NULL,
    key         text NOT NULL,
    note        text NOT NULL DEFAULT '',
    -- at — время события от источника (если он его прислал).
    at          timestamptz NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    cameras     int NOT NULL DEFAULT 0,
    UNIQUE (source, key, at)
);

CREATE INDEX IF NOT EXISTS idx_trigger_events_received
    ON trigger_events (received_at DESC);
