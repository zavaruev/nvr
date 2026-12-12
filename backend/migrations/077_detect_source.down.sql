ALTER TABLE detection_settings
    DROP CONSTRAINT IF EXISTS detection_settings_detect_source_check;

ALTER TABLE detection_settings
    DROP COLUMN IF EXISTS detect_source;
