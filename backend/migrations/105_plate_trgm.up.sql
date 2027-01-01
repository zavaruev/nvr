-- Поиск по номеру: похожие номера и триграммный индекс.
--
-- Зачем. OCR путает цифры региона чаще всего: один и тот же автомобиль за
-- неделю читается как K136TK147, K136TK74, K136TK16, K136TK767. Поиск по
-- полному номеру находил только те проезды, где регион угадан так же.
-- Триграммы дают две вещи: ILIKE '%номер%' перестаёт читать всю таблицу,
-- а similarity() находит похожий номер с ошибкой чтения.
--
-- Расширение ставим с перехватом ошибки: установка, где его поставить не
-- дают, продолжит работать с точным поиском по номеру — обработчик
-- спрашивает у базы, есть ли pg_trgm, и без него условие похожести не
-- добавляет.
DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_trgm;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'pg_trgm недоступен, поиск по номеру остаётся точным: %', SQLERRM;
END $$;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        RETURN;
    END IF;

    -- Индекс по выражению: номер лежит в метаданных события, отдельной
    -- колонки у него нет. gin_trgm_ops обслуживает и ILIKE '%...%', и
    -- сравнение похожести.
    EXECUTE 'CREATE INDEX IF NOT EXISTS idx_detection_events_plate_trgm
             ON detection_events USING gin ((metadata->>''plate_text'') gin_trgm_ops)';
END $$;
