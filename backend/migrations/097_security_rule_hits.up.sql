-- История сработок сценариев: что сработало, по какому кадру и что сделало.
--
-- Зачем. В правилах были только счётчик и время последней сработки, и по
-- ним нельзя ответить на вопрос оператора «почему в 12:58 открылась
-- калитка»: не видно ни кадра, ни человека, ни уверенности совпадения.
-- Теперь каждая сработка — строка со ссылкой на событие (по ней в
-- интерфейсе показывается снимок) и перечнем выполненных действий.
--
-- event_id — событие детекции; у события СКУД его нет, поэтому nullable и
-- без внешнего ключа: история сработок должна переживать чистку архива, а
-- снимок по удалённому событию просто не покажется.
-- at — время события (не время записи): контроллер СКУД отдаёт журнал с
-- задержкой, и «когда сработало» должно совпадать с журналом событий.
-- similarity — похожесть совпадения со справочником (0, если совпадения нет).
-- actions — что выполнил сценарий: озвучка (текст), открытие двери, канал
-- уведомления, запись, PTZ, HTTP, Home Assistant.
CREATE TABLE IF NOT EXISTS security_rule_hits (
    id           bigserial PRIMARY KEY,
    rule_id      uuid        NOT NULL REFERENCES security_rules(id) ON DELETE CASCADE,
    rule_name    text        NOT NULL DEFAULT '',
    at           timestamptz NOT NULL,
    camera_id    uuid,
    camera_name  text        NOT NULL DEFAULT '',
    event_id     uuid,
    object_class text        NOT NULL DEFAULT '',
    matched_id   uuid,
    matched_name text        NOT NULL DEFAULT '',
    plate_text   text        NOT NULL DEFAULT '',
    similarity   double precision NOT NULL DEFAULT 0,
    confidence   double precision NOT NULL DEFAULT 0,
    detail       text        NOT NULL DEFAULT '',
    actions      jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_security_rule_hits_rule_at
    ON security_rule_hits (rule_id, at DESC);

CREATE INDEX IF NOT EXISTS idx_security_rule_hits_at
    ON security_rule_hits (at DESC);
