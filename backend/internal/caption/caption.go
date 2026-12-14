// Package caption — текстовые описания событий, посчитанные зрячей моделью.
//
// Зачем. Класс, цвет и вектор приблизительны: «person · red» — это и
// женщина в красном платье, и мужчина в красной куртке. Описание словами
// добавляет то, чего в признаках нет, и по нему работает обычный
// полнотекстовый поиск с русской морфологией.
//
// Почему в фоне и с очередью. Подпись стоит секунды видеокарты, а события
// идут потоком. Считать её в обработчике события нельзя: очередь кадров
// начнёт расти, и детекция отстанет. Поэтому задания копятся в маленькой
// очереди, а при переполнении просто отбрасываются — подпись необязательна,
// детекция важнее.
package caption

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/llm"
	"github.com/rs/zerolog/log"
)

// Пределы работы очереди подписей.
//
// Подпись — украшение, а не условие работы: описание кадра нужно, чтобы
// оператор понял событие, но само событие и снимок живут без него. Поэтому
// очередь не копит долги: старое задание выбрасывается, а замолчавшая
// модель не держит обработчик по таймауту на каждом кадре.
const (
	// captionTimeout — предел на одну подпись. На видеокарте это секунды,
	// на процессоре — десятки; полторы минуты с запасом.
	captionTimeout = 90 * time.Second
	// maxQueueAge — задание старше этого возраста не считается вовсе.
	// Описание события пятиминутной давности оператору уже не нужно,
	// а очередь из таких заданий занимает место живых.
	maxQueueAge = 5 * time.Minute
	// failureCooldown — пауза после трёх неудач подряд: модель, которая
	// не отвечает, всё равно не ответит следующему кадру.
	failureCooldown = 2 * time.Minute
)

// Config — настройки подписей.
type Config struct {
	// Model — зрячая модель на том же OpenAI-совместимом сервере, что и
	// разбор запросов (например qwen2.5vl:3b).
	Model string
	// QueueSize — сколько заданий ждут обработки. Больше не нужно: при
	// пике событий часть подписей просто не посчитается.
	QueueSize int
}

// Publisher — шина живых событий.
//
// Подпись приходит позже самого события, поэтому клиенты узнают о ней
// отдельным сообщением: карточка тревоги допишется, если она ещё на экране.
type Publisher interface {
	Publish(ev live.Event)
}

// Client ставит задания на подпись и пишет результат в базу.
type Client struct {
	llm   *llm.Client
	db    *pgxpool.Pool
	model string
	queue chan job
	// loader читает снимок события из хранилища — нужен для дозаполнения
	// подписей у событий, оставшихся без описания.
	loader func(ctx context.Context, path string) ([]byte, error)
	// publisher — необязательная шина живых событий: без неё подпись
	// попадёт только в архив, и клиенты увидят её при следующем запросе.
	publisher Publisher

	// dropped считает отброшенные задания: по нему видно в журнале, что
	// очередь мала, а не что модель молчит.
	dropped atomic.Int64
	// stale — задания, пропущенные из-за возраста: пока модель считала
	// предыдущий кадр, оператор уже посмотрел событие.
	stale atomic.Int64
	// lastDuration — сколько заняла последняя удачная подпись. По нему
	// видно, что модель отвечает в десятки раз дольше обычного.
	lastDuration atomic.Int64
	// failures — сколько подписей подряд не удались.
	failures atomic.Int64
	// cooledUntil — до какого времени задания отбрасываются: модель не
	// отвечает, и ждать её по минуте на кадр бессмысленно.
	coolMu      sync.Mutex
	cooledUntil time.Time
}

type job struct {
	eventID  uuid.UUID
	cameraID string
	jpeg     []byte
	// facts — признаки машины от движка атрибутов: марка, цвет, год.
	// Передаются в промпт зрячей модели, чтобы подпись называла ту же
	// машину, что лежит в признаках события. Пусто у событий без
	// атрибутов — тогда подпись считается как раньше.
	facts    []string
	queuedAt time.Time
}

// New собирает клиент подписей. nil llm означает «подписи выключены» —
// вернётся nil, и вызывающий код ничего не делает.
func New(llmClient *llm.Client, db *pgxpool.Pool, cfg Config) *Client {
	if llmClient == nil || db == nil {
		return nil
	}
	if cfg.Model == "" {
		cfg.Model = "qwen2.5vl:3b"
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 64
	}
	client := &Client{
		llm:   llmClient,
		db:    db,
		model: cfg.Model,
		queue: make(chan job, cfg.QueueSize),
	}
	go client.worker()
	log.Info().Str("model", cfg.Model).Int("queue", cfg.QueueSize).
		Msg("подписи событий: зрячая модель")
	return client
}

// Enabled сообщает, включены ли подписи.
func (c *Client) Enabled() bool { return c != nil }

// WithSnapshotLoader подключает чтение снимка по сохранённому пути.
//
// Нужно для дозаполнения: у старых событий картинки в памяти уже нет,
// и взять её можно только из хранилища (локальный диск или S3).
func (c *Client) WithSnapshotLoader(fn func(ctx context.Context, path string) ([]byte, error)) *Client {
	if c == nil {
		return nil
	}
	c.loader = fn
	return c
}

// Backfill ставит на подпись события, оставшиеся без описания.
//
// Зачем. Подпись считается только для живого события, а модель может
// молчать часами: у установки без видеокарты каждый ответ упирался в
// таймаут, и события за это время остались без описаний. Задним числом
// их никто не пересчитывал — в журнале появлялись кадры с пустой подписью,
// и со стороны это выглядело как «подписи пропали».
//
// Ограничения намеренные: берём только недавние события (старое описание
// оператору уже не нужно) и понемногу за проход, чтобы дозаполнение не
// занимало очередь живых событий.
func (c *Client) Backfill(ctx context.Context, since time.Duration, limit int) (int, error) {
	if c == nil || c.db == nil || c.loader == nil || limit <= 0 {
		return 0, nil
	}
	if c.cooling() {
		return 0, nil
	}

	rows, err := c.db.Query(ctx, `
		SELECT e.id, e.camera_id, e.snapshot_path
		FROM detection_events e
		LEFT JOIN event_captions cap ON cap.event_id = e.id
		WHERE cap.event_id IS NULL
		  AND e.snapshot_path <> ''
		  AND e.timestamp > now() - $1::interval
		ORDER BY e.timestamp DESC
		LIMIT $2`,
		fmt.Sprintf("%d seconds", int(since.Seconds())), limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type pending struct {
		id     uuid.UUID
		camera uuid.UUID
		path   string
	}
	var items []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.camera, &p.path); err != nil {
			return 0, err
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	queued := 0
	for _, p := range items {
		if c.cooling() {
			break
		}
		// Снимок читаем здесь, а не в воркере: у хранилища свой таймаут,
		// и битый путь не должен останавливать очередь подписей.
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		jpeg, err := c.loader(readCtx, p.path)
		cancel()
		if err != nil || len(jpeg) == 0 {
			log.Debug().Err(err).Str("path", p.path).
				Msg("дозаполнение подписей: снимок не прочитан")
			continue
		}
		before := c.dropped.Load()
		c.Submit(p.id, p.camera.String(), jpeg, nil)
		if c.dropped.Load() == before {
			queued++
		}
	}
	return queued, nil
}

// WithPublisher подключает шину живых событий: посчитанная подпись уходит
// клиентам сразу, а не только в базу.
func (c *Client) WithPublisher(p Publisher) *Client {
	if c == nil {
		return nil
	}
	c.publisher = p
	return c
}

// Submit ставит событие в очередь на подпись.
//
// facts — признаки машины (марка, цвет, год) от движка атрибутов. Они уже
// отфильтрованы настройками приёма, поэтому в подпись не попадёт того,
// что оператор принимать отказался. Пустой список означает обычную подпись.
//
// Неблокирующий: если очередь полна, задание отбрасывается и это видно в
// журнале по счётчику. Ждать здесь нельзя — обработчик события держит
// NATS-сообщение и задерживает остальные.
func (c *Client) Submit(eventID uuid.UUID, cameraID string, jpeg []byte, facts []string) {
	if c == nil || len(jpeg) == 0 {
		return
	}
	if c.cooling() {
		// Модель недавно не ответила: задание только займёт очередь.
		c.dropped.Add(1)
		return
	}
	select {
	case c.queue <- job{eventID: eventID, cameraID: cameraID, jpeg: jpeg, facts: facts, queuedAt: time.Now()}:
	default:
		if dropped := c.dropped.Add(1); dropped%50 == 1 {
			log.Warn().Int64("dropped", dropped).
				Msg("очередь подписей переполнена — часть событий останется без описания")
		}
	}
}

// worker по очереди описывает кадры и сохраняет результат.
func (c *Client) worker() {
	for item := range c.queue {
		// Пока модель считала предыдущий кадр, событие успело устареть:
		// описание к нему уже никто не читает, а место в очереди оно
		// занимает. Такие задания выбрасываем, а не считаем.
		if !item.queuedAt.IsZero() && time.Since(item.queuedAt) > maxQueueAge {
			c.stale.Add(1)
			continue
		}

		// Отдельный таймаут на одну подпись: модель может быть занята,
		// и одно зависшее задание не должно останавливать очередь.
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), captionTimeout)
		text, err := c.llm.CaptionImageFacts(ctx, item.jpeg, c.model, item.facts)
		cancel()
		if err != nil {
			// Модель недоступна, занята или вернула ошибку — событие
			// обойдётся без подписи. Но если так повторяется, очередь
			// перестаёт двигаться: помечаем модель «остывающей» и на время
			// перестаём ставить задания, чтобы не тратить по минуте на
			// каждый кадр впустую.
			failed := c.failures.Add(1)
			if failed < 3 {
				log.Warn().Err(err).Str("event_id", item.eventID.String()[:8]).
					Int64("подряд", failed).Msg("не удалось посчитать подпись события")
			} else if failed == 3 {
				log.Warn().Err(err).
					Msg("подписи событий: модель не отвечает, очередь на паузе")
				c.cooldown(failureCooldown)
			}
			continue
		}
		c.failures.Store(0)
		c.lastDuration.Store(time.Since(started).Milliseconds())
		c.save(item.eventID, item.cameraID, text)
	}
}

// cooling сообщает, действует ли пауза после серии неудач.
func (c *Client) cooling() bool {
	c.coolMu.Lock()
	defer c.coolMu.Unlock()
	return time.Now().Before(c.cooledUntil)
}

// cooldown ставит очередь на паузу: задания в это время отбрасываются.
func (c *Client) cooldown(d time.Duration) {
	c.coolMu.Lock()
	defer c.coolMu.Unlock()
	c.cooledUntil = time.Now().Add(d)
}

// Stats — состояние очереди подписей.
//
// Нужно, чтобы ответить на вопрос «почему у событий нет описаний»: очередь
// переполнена (модель медленная), задания устарели или модель не отвечает.
type Stats struct {
	// Queued — сколько заданий ждёт.
	Queued int
	// Dropped — сколько отброшено из-за переполнения очереди.
	Dropped int64
	// Stale — сколько пропущено как устаревшие.
	Stale int64
	// LastMs — сколько заняла последняя удачная подпись.
	LastMs int64
	// Failures — неудач подряд.
	Failures int64
	// Cooling — модель на паузе после серии неудач.
	Cooling bool
}

// Stats возвращает текущее состояние очереди.
func (c *Client) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	return Stats{
		Queued:   len(c.queue),
		Dropped:  c.dropped.Load(),
		Stale:    c.stale.Load(),
		LastMs:   c.lastDuration.Load(),
		Failures: c.failures.Load(),
		Cooling:  c.cooling(),
	}
}

// save записывает подпись в базу и сообщает о ней клиентам.
func (c *Client) save(eventID uuid.UUID, cameraID, text string) {
	if text == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Конфликт игнорируется: повторная доставка события не должна
	// переписывать уже посчитанную подпись. По числу вставленных строк
	// видно, надо ли сообщать о подписи клиентам — иначе повторная
	// доставка рассылала бы один и тот же текст заново.
	tag, err := c.db.Exec(ctx, `
		INSERT INTO event_captions (event_id, text, model)
		VALUES ($1, $2, $3)
		ON CONFLICT (event_id) DO NOTHING
	`, eventID, text, c.model)
	if err != nil {
		log.Warn().Err(err).Str("event_id", eventID.String()[:8]).
			Msg("не удалось сохранить подпись события")
		return
	}

	// Камера в событии обязательна: по ней поток отсеивает чужие камеры,
	// и без неё описание ушло бы всем, кому разрешён журнал.
	if tag.RowsAffected() > 0 {
		c.notify(eventID, cameraID, text)
	}
}

// notify сообщает клиентам о готовой подписи.
//
// Отдельным методом, а не строкой в save: без базы этот путь иначе не
// проверить, а именно он решает, увидит ли оператор описание сразу.
func (c *Client) notify(eventID uuid.UUID, cameraID, text string) {
	if c == nil || c.publisher == nil {
		return
	}
	c.publisher.Publish(live.Event{
		Type:     "caption",
		EventID:  eventID.String(),
		CameraID: cameraID,
		Caption:  text,
	})
}
