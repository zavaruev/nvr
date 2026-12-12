-- Расписание охраны: когда какой режим включать.
--
-- Зачем не в cron и не в планировщике ОС. Расписание — часть охраны: оно
-- живёт рядом с зонами и правилами, правится из того же экрана и видно в
-- журнале переключений с автором «schedule». Внешний cron пришлось бы
-- синхронизировать с базой вручную.

CREATE TABLE IF NOT EXISTS security_schedules (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Код режима, который включается (perimeter, full, пресет).
    mode_code    text NOT NULL,
    -- Дни недели: 0=воскресенье … 6=суббота (как в Go).
    weekdays     smallint[] NOT NULL DEFAULT '{0,1,2,3,4,5,6}',
    start_time   time NOT NULL,
    end_time     time NOT NULL,
    -- Исключения: праздники и дни без охраны.
    except_dates date[] NOT NULL DEFAULT '{}',
    -- Пересечения решаются приоритетом: больше — главнее. Так «полная
    -- охрана в новогоднюю ночь» перекрывает обычный ночной периметр.
    priority     int NOT NULL DEFAULT 0,
    active       boolean NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_security_schedules_active
    ON security_schedules (active, priority DESC);
