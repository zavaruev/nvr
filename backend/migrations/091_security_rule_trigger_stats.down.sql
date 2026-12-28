ALTER TABLE security_rules DROP COLUMN IF EXISTS last_trigger_detail;
ALTER TABLE security_rules DROP COLUMN IF EXISTS last_triggered_at;
ALTER TABLE security_rules DROP COLUMN IF EXISTS triggered_count;
