-- Задачи наблюдения: подписки, созданные словами.
--
-- «Сообщи, когда увидишь номер 132», «предупреди, если появится Катя» —
-- это не поиск по архиву (saved_searches), а подписка на БУДУЩИЕ события
-- для конкретного человека. Отличие принципиальное: у подписки есть
-- адресат, поэтому она и живёт отдельной таблицей.
--
-- Критерии хранятся разобранными, как в saved_searches: сравнение с
-- событием должно быть сравнением массивов и строк, а не разбором
-- исходной фразы на каждом кадре. Исходный текст остаётся для показа.
CREATE TABLE IF NOT EXISTS watch_tasks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Заголовок, который видит человек в списке задач.
    title text NOT NULL,
    -- Как человек сказал на самом деле — для показа и повторного разбора.
    source_text text NOT NULL DEFAULT '',
    -- Кто создал задачу. NULL допустим: задачу мог завести сервер, а не
    -- учётная запись (например, при переносе настроек).
    created_by uuid REFERENCES users(id) ON DELETE CASCADE,
    -- Куда доставлять: telegram (target = chat_id) или push (target = user_id).
    channel text NOT NULL DEFAULT 'telegram',
    target text NOT NULL DEFAULT '',

    -- Критерии события. Пустой массив означает «не ограничивать».
    detection_kinds text[] NOT NULL DEFAULT '{}',
    object_classes  text[] NOT NULL DEFAULT '{}',
    colors          text[] NOT NULL DEFAULT '{}',
    camera_ids      uuid[] NOT NULL DEFAULT '{}',
    -- known / unknown / blocked: «незнакомый человек» задаётся через unknown.
    match_types     text[] NOT NULL DEFAULT '{}',
    -- Человек: и по имени из события, и по идентификатору лица. Имя спасает
    -- при переименовании и слиянии дублей, идентификатор — от совпадения имён.
    person_names    text[] NOT NULL DEFAULT '{}',
    face_ids        uuid[] NOT NULL DEFAULT '{}',
    -- Номера: [{"mode":"contains","value":"132"}]. Режимы — contains,
    -- exact, region. Отдельный jsonb, потому что это список правил, а не
    -- просто набор значений.
    plate_patterns  jsonb  NOT NULL DEFAULT '[]',

    -- Смысловой критерий (CLIP): «красная машина». Вектор запроса считается
    -- один раз и кэшируется в памяти, в базе лежит только текст.
    semantic boolean NOT NULL DEFAULT false,
    query_text text NOT NULL DEFAULT '',
    min_score real NOT NULL DEFAULT 0.2,

    -- Что прикладывать к уведомлению.
    send_snapshot boolean NOT NULL DEFAULT true,
    send_clip boolean NOT NULL DEFAULT false,
    -- Антиспам: не чаще одного сообщения на «задача|личность|камера».
    -- Одна машина за поездку даёт серию событий, и без задержки человек
    -- получил бы десяток одинаковых сообщений.
    cooldown_minutes int NOT NULL DEFAULT 10,
    -- Сработать один раз и выключиться.
    once boolean NOT NULL DEFAULT false,

    active boolean NOT NULL DEFAULT true,
    -- Срок действия: NULL — бессрочно.
    expires_at timestamptz,

    triggered_count int NOT NULL DEFAULT 0,
    last_triggered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Матчинг идёт по кэшу в памяти, но этот индекс нужен перечитыванию кэша:
-- активных задач должно быть мало, а неактивных со временем много.
CREATE INDEX IF NOT EXISTS idx_watch_tasks_active
    ON watch_tasks (active) WHERE active = true;

CREATE INDEX IF NOT EXISTS idx_watch_tasks_owner
    ON watch_tasks (created_by);

COMMENT ON TABLE watch_tasks IS
    'Задачи наблюдения: адресные подписки на события по критериям';
COMMENT ON COLUMN watch_tasks.plate_patterns IS
    'Правила сравнения номеров: [{"mode":"contains|exact|region","value":"..."}]';
COMMENT ON COLUMN watch_tasks.target IS
    'Адресат: chat_id для telegram, user_id для push';
