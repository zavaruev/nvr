ALTER TABLE watch_tasks
    DROP COLUMN IF EXISTS speak_text,
    DROP COLUMN IF EXISTS speak_voice;
