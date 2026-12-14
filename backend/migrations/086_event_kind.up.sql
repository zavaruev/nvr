-- Тип события отдельной колонкой.
--
-- Зачем. До сих пор тип события и класс объекта жили в одной колонке
-- object_class: там лежит и «person», и «plate», и «face», а пересечение
-- линии узнавалось по ключу crossing в metadata. Для фильтров это путаница:
-- «показать все номера» и «показать все объекты класса X» — разные вопросы, а
-- колонка одна. Со следующими режимами (забытый предмет, пропажа, дым)
-- путаница стала бы хуже: «smoke» и «backpack» в одной колонке не отличить.
--
-- Колонка отдельная, object_class остаётся классом объекта (person, backpack,
-- …). Старые строки заполняются по тем же правилам, что применяет детектор.
ALTER TABLE detection_events
    ADD COLUMN IF NOT EXISTS event_kind text NOT NULL DEFAULT 'object';

UPDATE detection_events
   SET event_kind = CASE
           WHEN object_class = 'face' THEN 'face'
           WHEN object_class = 'plate' THEN 'plate'
           WHEN metadata ? 'crossing' THEN 'line'
           ELSE 'object'
       END
 WHERE event_kind = 'object';

-- Фильтр журнала всегда «камера + тип (+ период)»: без составного индекса
-- выборка «только пересечения линии за сутки» на большой таблице читала бы
-- всю историю камеры.
CREATE INDEX IF NOT EXISTS idx_detection_events_kind_time
    ON detection_events(camera_id, event_kind, timestamp DESC);

COMMENT ON COLUMN detection_events.event_kind IS
    'Тип события: object, line, face, plate; далее abandoned, removed, smoke';
