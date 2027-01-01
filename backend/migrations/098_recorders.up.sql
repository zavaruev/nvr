-- Видеорегистраторы (DVR/NVR/HVR) как отдельная сущность.
--
-- Зачем. Камера и регистратор — разные устройства: у регистратора свои
-- каналы, свой диск и свой архив, и через ONVIF/RTSP о них не узнать.
-- Оператор добавляет регистратор один раз, а сервер сам опрашивает его:
-- какие каналы живут, ведётся ли запись, есть ли диск и сколько на нём
-- места. Каму, подключённую к регистратору, не надо заводить вручную —
-- её подключают из карточки регистратора, и в камере запоминается, с
-- какого регистратора и канала она взята.
--
-- password хранится открыто, как и у камер: сервер сам ходит в устройство
-- по протоколу производителя, и без пароля опрос невозможен.
CREATE TABLE IF NOT EXISTS recorders (
    id             uuid        PRIMARY KEY,
    name           text        NOT NULL,
    -- Производитель в наших обозначениях: xiongmai (DVRIP), далее — другие.
    vendor         text        NOT NULL DEFAULT 'xiongmai',
    host           text        NOT NULL,
    -- Порт протокола; 0 — порт по умолчанию для этого производителя.
    port           integer     NOT NULL DEFAULT 0,
    username       text        NOT NULL DEFAULT '',
    password       text        NOT NULL DEFAULT '',
    model          text        NOT NULL DEFAULT '',
    firmware       text        NOT NULL DEFAULT '',
    serial         text        NOT NULL DEFAULT '',
    channels_total integer     NOT NULL DEFAULT 0,
    online         boolean     NOT NULL DEFAULT false,
    last_seen_at   timestamptz,
    -- Почему устройство не ответило при последнем опросе. Пусто — онлайн.
    last_error     text        NOT NULL DEFAULT '',
    -- Часы устройства: по ним строится архив регистратора, и расхождение с
    -- настоящим временем оператор должен видеть.
    device_time    timestamptz,
    -- Разделы дисков: [{number,size_mb,free_mb,ready}]. Пустой массив —
    -- диска нет (регистратор без HDD).
    disks          jsonb       NOT NULL DEFAULT '[]'::jsonb,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- Каналы регистратора: обновляются при каждом опросе.
--
-- camera_id — камера, заведённая в NVR по этому каналу (RTSP). Пусто —
-- канал ещё не подключён к серверу. ON DELETE SET NULL: удаление камеры не
-- должно ломать карточку регистратора, канал просто станет «не подключён».
CREATE TABLE IF NOT EXISTS recorder_channels (
    recorder_id uuid        NOT NULL REFERENCES recorders(id) ON DELETE CASCADE,
    channel     integer     NOT NULL,
    name        text        NOT NULL DEFAULT '',
    online      boolean     NOT NULL DEFAULT false,
    recording   boolean     NOT NULL DEFAULT false,
    bitrate     integer     NOT NULL DEFAULT 0,
    camera_id   uuid        REFERENCES cameras(id) ON DELETE SET NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (recorder_id, channel)
);

-- Обратный поиск: по камере понять, с какого она регистратора и канала
-- (нужен архиву, когда источник — регистратор).
CREATE INDEX IF NOT EXISTS idx_recorder_channels_camera
    ON recorder_channels (camera_id) WHERE camera_id IS NOT NULL;
