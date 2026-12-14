DROP INDEX IF EXISTS idx_detection_events_kind_time;
ALTER TABLE detection_events DROP COLUMN IF EXISTS event_kind;
