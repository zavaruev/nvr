ALTER TABLE watch_tasks
    DROP COLUMN IF EXISTS speak_camera_ids;

-- Возврат канала озвучки из списка каналов: обратное преобразование нужно,
-- чтобы откат схемы не оставил в задачах ссылку на несуществующий канал.
UPDATE watch_tasks
   SET channels = array_remove(channels, 'tts');
