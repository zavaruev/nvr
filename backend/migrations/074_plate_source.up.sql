-- Кто читает номер машины: наш сервер или сама камера.
--
-- Раньше выбора не было: OCR всегда делал ai-detector на GPU сервера. На
-- камерах OpenIPC с прошивкой Ultimate появилось чтение номеров на своём
-- NPU: камера отдаёт готовый текст и кадр, и там, где она это умеет,
-- считать то же самое на сервере незачем — видеокарта остаётся свободной
-- для того, чего камера не умеет.
--
-- Значения:
--   server — читает наш OCR (поведение по умолчанию, ничего не меняется);
--   camera — читает камера, сервер только принимает и пишет в журнал;
--   both   — оба сразу: нужно, чтобы сравнить качество на живых номерах;
--   off    — номера не читает никто.
--
-- Отдельное поле, а не «есть ли plate в detect_types»: detect_types
-- управляет тем, что делает наш детектор, и по нему нельзя понять, что
-- чтение уже приходит от камеры.
ALTER TABLE detection_settings
    ADD COLUMN IF NOT EXISTS plate_source varchar(16) NOT NULL DEFAULT 'server';

ALTER TABLE detection_settings
    DROP CONSTRAINT IF EXISTS detection_settings_plate_source_check;

ALTER TABLE detection_settings
    ADD CONSTRAINT detection_settings_plate_source_check
    CHECK (plate_source IN ('off', 'server', 'camera', 'both'));
