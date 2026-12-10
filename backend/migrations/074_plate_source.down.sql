-- Возврат к единственному источнику номеров — нашему OCR на сервере.
ALTER TABLE detection_settings
    DROP CONSTRAINT IF EXISTS detection_settings_plate_source_check;

ALTER TABLE detection_settings
    DROP COLUMN IF EXISTS plate_source;
