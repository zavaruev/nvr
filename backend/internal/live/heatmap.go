package live

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
)

// GridW и GridH — размер сетки тепловой карты.
//
// 32×18 — не случайность: столько же, сколько клеток в стандартном кадре
// 16:9, если резать его на 32 части по ширине. Мельче — карта выглядит
// шумом, крупнее — «горячей» становится половина двора.
const (
	GridW = 32
	GridH = 18
)

// heatmapClasses — кто считается в тепловой карте по умолчанию.
//
// Только люди: карта нужна для ответа «где собираются посетители». Машины и
// животные попали бы в ту же карту и смешали бы картину — проезд машины по
// двору делает горячим весь двор.
var heatmapClasses = map[string]bool{"person": true}

// HeatmapCollector накапливает попадания объектов в клетки сетки.
//
// Почему в памяти, а не сразу в базу. Треки приходят на каждый кадр анализа
// (несколько раз в секунду с камеры), и запись на каждое попадание означала
// бы тысячи UPDATE в секунду ради одной цифры. Здесь считаем в памяти и
// сбрасываем накопленное раз в FlushInterval — пострадать от падения сервера
// может не больше последнего интервала, а это для тепловой карты не жалко.
type HeatmapCollector struct {
	mu     sync.Mutex
	counts map[heatKey]int
}

// heatKey — клетка за конкретный час на конкретной камере.
type heatKey struct {
	CameraID uuid.UUID
	Bucket   time.Time
	X        int16
	Y        int16
}

// NewHeatmapCollector создаёт пустой сборщик.
func NewHeatmapCollector() *HeatmapCollector {
	return &HeatmapCollector{counts: make(map[heatKey]int)}
}

// Collect учитывает один кадр: каждый объект подходящего класса добавляет
// попадание в клетку, где находится его центр.
//
// Центр, а не вся рамка: рамка человека занимает несколько клеток, и у
// калитки, куда он подходит ближе всего, она «перегревала» бы сразу
// четверть карты. Центр даёт одну точку — накопление показывает именно
// время нахождения в месте.
func (c *HeatmapCollector) Collect(cameraID uuid.UUID, boxes []TrackBox, frameW, frameH int, at time.Time) {
	if c == nil || frameW <= 0 || frameH <= 0 {
		return
	}
	// Час считается по местному времени сервера: оператору нужны «часы суток»,
	// а не срезы по UTC. Округляем вниз, чтобы все попадания за час легли в
	// одну строку.
	bucket := at.Truncate(time.Hour)

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range boxes {
		if !heatmapClasses[b.Class] {
			continue
		}
		// Координаты объекта — в пикселях кадра; переводим в доли, а затем в
		// клетки. За пределами кадра объект быть не может, но запасная
		// проверка нужна: детектор может прислать рамку, вылезающую за край.
		cx := (b.X + b.W/2) / float64(frameW)
		cy := (b.Y + b.H/2) / float64(frameH)
		if cx < 0 || cx >= 1 || cy < 0 || cy >= 1 {
			continue
		}
		x := int16(cx * GridW)
		y := int16(cy * GridH)
		if x >= GridW {
			x = GridW - 1
		}
		if y >= GridH {
			y = GridH - 1
		}
		c.counts[heatKey{CameraID: cameraID, Bucket: bucket, X: x, Y: y}]++
	}
}

// Flush записывает накопленное в базу и очищает буфер.
//
// Upsert, а не insert: за один час клетка накапливается из нескольких
// сбросов (и из нескольких экземпляров коллектора после перезапуска), и
// вставка падала бы на конфликте ключа, теряя весь последний интервал.
func (c *HeatmapCollector) Flush(ctx context.Context, db *pgxpool.Pool) error {
	if c == nil || db == nil {
		return nil
	}

	c.mu.Lock()
	if len(c.counts) == 0 {
		c.mu.Unlock()
		return nil
	}
	batch := c.counts
	c.counts = make(map[heatKey]int)
	c.mu.Unlock()

	// Одним запросом на клетку: строк за интервал немного (десятки-сотни),
	// а отдельные INSERT в цикле держали бы соединение дольше нужного.
	for k, hits := range batch {
		if _, err := db.Exec(ctx, `
			INSERT INTO heatmap_cells (camera_id, bucket, cell_x, cell_y, hits)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (camera_id, bucket, cell_x, cell_y)
			DO UPDATE SET hits = heatmap_cells.hits + EXCLUDED.hits
		`, k.CameraID, k.Bucket, k.X, k.Y, hits); err != nil {
			// Возвращаем несохранённое обратно и выходим: терять накопленное
			// при временной недоступности базы незачем, а следующий сброс
			// попробует снова.
			c.mu.Lock()
			for key, n := range batch {
				c.counts[key] += n
			}
			c.mu.Unlock()
			log.Warn().Err(err).Msg("не удалось сохранить тепловую карту")
			return err
		}
	}
	return nil
}

// RunHeatmapFlusher сбрасывает накопленное по таймеру до отмены контекста.
//
// Отдельная горутина, а не вызов из обработчика треков: у обработчика
// горячий путь (каждый кадр), и поход в базу там недопустим.
func RunHeatmapFlusher(ctx context.Context, collector *HeatmapCollector, db *pgxpool.Pool, interval time.Duration) {
	if collector == nil || db == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Последний сброс при остановке: без него терялся бы хвост до
			// интервала, а при частых перезапусках карта бы не росла.
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = collector.Flush(flushCtx, db)
			cancel()
			return
		case <-ticker.C:
			flushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_ = collector.Flush(flushCtx, db)
			cancel()
		}
	}
}
