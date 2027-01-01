ALTER TABLE security_rules
    DROP COLUMN IF EXISTS max_speed_kmh,
    DROP COLUMN IF EXISTS min_speed_kmh;
ALTER TABLE detection_settings DROP COLUMN IF EXISTS speed;
