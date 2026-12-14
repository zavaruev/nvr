ALTER TABLE watch_tasks
    DROP COLUMN IF EXISTS notify_to_min,
    DROP COLUMN IF EXISTS notify_from_min,
    DROP COLUMN IF EXISTS message_text,
    DROP COLUMN IF EXISTS channels;
