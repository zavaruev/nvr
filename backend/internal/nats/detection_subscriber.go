package nats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/vector"
	"github.com/rs/zerolog/log"
)

type DetectionEvent struct {
	CameraID    string             `json:"camera_id"`
	Timestamp   float64            `json:"timestamp"`
	ObjectClass string             `json:"object_class"`
	Confidence  float64            `json:"confidence"`
	BBox        map[string]float64 `json:"bbox"`
	TrackID     *int               `json:"track_id"`
	// SnapshotJPEG — кадр события в base64. Передаётся детектором,
	// чтобы бэкенд сохранил снимок в выбранное хранилище.
	SnapshotJPEG string         `json:"snapshot_jpeg,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	// RecognizeFace — лицо на кадре: эмбеддинг для сравнения со справочником.
	RecognizeFace *FaceProbe `json:"recognize_face,omitempty"`
	// RecognizePlate — распознанный номер автомобиля.
	RecognizePlate *PlateProbe `json:"recognize_plate,omitempty"`
	// Embedding — вектор CLIP по вырезу объекта: основа поиска по смыслу.
	// Детектор считает его сам (у него есть модель), бэкенд только хранит.
	Embedding []float32 `json:"embedding,omitempty"`
	// EmbeddingModel — имя модели, посчитавшей вектор: сравнивать векторы
	// разных моделей между собой нельзя.
	EmbeddingModel string `json:"embedding_model,omitempty"`
}

// FaceProbe — данные лица для сопоставления со справочником.
// Эмбеддинг приходит от детектора: сравнивать векторы в Go быстрее,
// чем гонять кадры в модель повторно.
type FaceProbe struct {
	Embedding []float32 `json:"embedding"`
}

// PlateProbe — результат OCR автомобильного номера.
type PlateProbe struct {
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
}

// RecognitionMatcher сопоставляет обнаруженное лицо или номер со справочником.
// Реализуется сервисом распознавания.
type RecognitionMatcher interface {
	// MatchFace ищет лицо по эмбеддингу и возвращает результат сопоставления.
	MatchFace(ctx context.Context, embedding []float32) domain.MatchResult
	// MatchPlate ищет номер в справочнике.
	MatchPlate(ctx context.Context, plate string) domain.MatchResult
}

// VoiceMatcher подписывает аудио-событие именем говорящего.
//
// Интерфейс, а не сервис: пакет nats не должен зависеть от service --
// сервис уже импортирует nats (вебхуки), и обратная зависимость замкнула
// бы цикл импортов.
type VoiceMatcher interface {
	MatchVoice(ctx context.Context, embedding []float32) domain.MatchResult
}

// DetectionSubscriber подписывается на NATS и сохраняет детекции в БД
type DetectionSubscriber struct {
	nc        *nats.Conn
	db        *pgxpool.Pool
	storage   SnapshotSaver
	recorder  EventRecorder
	recognize RecognitionMatcher
	// voice -- голосовая галерея картотеки. nil допустим: речь сохраняется
	// без подписи говорящего.
	voice    VoiceMatcher
	notifier Notifier
	// webhooks рассылает события внешним подписчикам (умный дом).
	webhooks WebhookDispatcher
	// mqtt публикует события в MQTT-шину в формате Frigate.
	mqtt MQTTDispatcher
	// live — поток событий для клиентов (тревоги на стене, всплывающие
	// карточки). Отдельно от webhooks: там получатель — чужая программа,
	// здесь — рабочие места операторов.
	live LiveBroadcaster
	// savedSearch — сохранённые поиски: совпало событие — уходит отдельное
	// уведомление. nil допустим: поиски могут быть не настроены.
	savedSearch SavedSearchMatcher
	// watch — задачи наблюдения: адресные подписки «сообщи мне, если...».
	// nil допустим: задач может не быть вовсе.
	watch WatchObserver
	// captioner — описания событий зрячей моделью. nil допустим: подписи
	// выключены, и событие сохраняется без описания.
	captioner CaptionSink
	// tracks — последние рамки кадра по камерам. Из них рисуется наложение
	// поверх видео: события пишутся эпизодами и для наложения не годятся.
	tracks *live.TrackStore
	// decisions — последние решения детектора: что прошло фильтры, что
	// отклонено и почему. Без них «камера видит машину, а события нет»
	// неотличимо от поломки.
	decisions *live.DecisionStore
}

// CaptionSink принимает кадры событий на текстовое описание.
//
// Интерфейс, а не конкретный клиент: подписчик не должен зависеть от
// модели и от порядка инициализации, а в тестах хватает заглушки.
type CaptionSink interface {
	Submit(eventID uuid.UUID, cameraID string, jpeg []byte)
}

// Notifier отправляет уведомления о событиях во внешние каналы.
//
// Интерфейс, а не конкретный сервис: подписчик не должен зависеть от
// пакета уведомлений и от способа доставки (Telegram, MAX).
type Notifier interface {
	// NotifyEvent отправляет уведомление. Вызов не блокирующий:
	// отправка в Telegram не должна задерживать сохранение событий.
	NotifyEvent(ctx context.Context, ev NotificationEvent)
}

// SavedSearchMatch — сохранённый поиск, которому соответствует событие.
type SavedSearchMatch struct {
	ID   uuid.UUID
	Name string
	// QueryText — исходный запрос: попадает в текст уведомления, чтобы
	// оператор сразу понимал, почему пришло сообщение.
	QueryText string
}

// SavedSearchMatcher находит сохранённые поиски под новое событие.
//
// Интерфейс, а не сервис: пакет nats не должен зависеть от service —
// сервис уже импортирует nats (вебхуки), и обратная зависимость замкнула
// бы цикл импортов.
type SavedSearchMatcher interface {
	// MatchEvent проверяет событие по сохранённым поискам. Вектор кадра
	// передаётся для смысловых поисков: у них критерий — косинус, а не
	// только класс и цвет.
	MatchEvent(cameraID uuid.UUID, objectClass, color, kind string,
		embedding []float32, embeddingModel string) []SavedSearchMatch
	MarkTriggered(ctx context.Context, id uuid.UUID)
}

// WatchEvent — событие для задач наблюдения.
//
// Отдельный тип, а не SavedSearchMatch: подписке нужно знать, КТО или ЧТО
// попал в кадр (лицо, номер, все триггеры сразу), а не только то, что
// событие было. Пакет nats не должен зависеть от пакета наблюдений,
// поэтому перевод делает адаптер рядом с точкой сборки.
type WatchEvent struct {
	EventID     uuid.UUID
	CameraID    uuid.UUID
	CameraName  string
	ObjectClass string
	Color       string
	Kind        string
	// TriggerType и TriggerDetail — главное срабатывание.
	TriggerType   string
	TriggerDetail string
	MatchedName   string
	MatchedID     uuid.UUID
	// MatchType — результат справочника: unknown, known, blocked.
	MatchType string
	// PlateText — сырой номер от OCR: в триггере он бывает подписан
	// («неизвестный: А123ВС»), а сравнивать нужно сам знак.
	PlateText      string
	Triggers       []WatchTrigger
	Embedding      []float32
	EmbeddingModel string
	Time           time.Time
	Snapshot       []byte
}

// WatchTrigger — одно срабатывание события.
type WatchTrigger struct {
	Type   string
	Detail string
}

// WatchObserver принимает событие и сам решает, каким задачам оно
// соответствует.
//
// Не возвращает совпадений намеренно: задержку повторов, доставку и
// выключение задачи после первого срабатывания ведёт сервис наблюдений.
// Подписчику детекций незачем знать эти подробности.
type WatchObserver interface {
	Observe(ctx context.Context, ev WatchEvent)
}

// SnapshotSaver сохраняет снимок события и возвращает путь к нему.
// Реализуется StorageService; вынесен в интерфейс, чтобы не тянуть
// сервисный слой в пакет nats.
type SnapshotSaver interface {
	SaveSnapshot(ctx context.Context, cameraID uuid.UUID, t time.Time, objectClass string, data []byte) (string, error)
}

func NewDetectionSubscriber(natsURL string, db *pgxpool.Pool) (*DetectionSubscriber, error) {
	nc, err := nats.Connect(natsURL)
	if err != nil {
		return nil, err
	}
	log.Info().Str("url", natsURL).Msg("connected to NATS for detection subscriber")
	return &DetectionSubscriber{nc: nc, db: db}, nil
}

// WithStorage подключает хранилище снимков. Без него события сохраняются
// без картинки — это допустимый режим работы.
func (s *DetectionSubscriber) WithStorage(saver SnapshotSaver) *DetectionSubscriber {
	s.storage = saver
	return s
}

// EventRecorder реагирует на события детекции (сборка видео с пребуфером).
// Реализуется RecordingManager.
type EventRecorder interface {
	HandleEvent(ctx context.Context, cameraID uuid.UUID, eventTime time.Time,
		triggerType domain.TriggerType, triggerDetail string)
}

// EventTriggersRecorder — запись архива с полным списком триггеров.
//
// Отдельный интерфейс, а не расширение EventRecorder: подписчик не должен
// ломаться, если запись подключат другой реализацией (например, заглушкой в
// тестах). Реализует его RecordingManager, и тогда в запись архива попадают
// все срабатывания события, а не только главное.
type EventTriggersRecorder interface {
	HandleEventTriggers(ctx context.Context, cameraID uuid.UUID,
		eventTime time.Time, triggers []domain.EventTrigger)
}

// WithRecording подключает запись видео по событиям.
func (s *DetectionSubscriber) WithRecording(rec EventRecorder) *DetectionSubscriber {
	s.recorder = rec
	return s
}

// WithSavedSearch подключает сохранённые поиски.
func (s *DetectionSubscriber) WithSavedSearch(matcher SavedSearchMatcher) *DetectionSubscriber {
	s.savedSearch = matcher
	return s
}

// WithWatch подключает задачи наблюдения.
func (s *DetectionSubscriber) WithWatch(observer WatchObserver) *DetectionSubscriber {
	s.watch = observer
	return s
}

// WithTracks подключает хранилище живых рамок кадра.
//
// Без него наложение в живом просмотре работает по событиям — как раньше:
// рамка появляется один раз за появление объекта, с задержкой.
func (s *DetectionSubscriber) WithTracks(store *live.TrackStore) *DetectionSubscriber {
	s.tracks = store
	return s
}

// WithDecisions подключает хранилище решений детектора.
//
// Решение — это «что система сделала с объектом кадра»: приняла, отклонила
// (и почему) или отдала другому каналу. Без них страница статистики может
// рассказать только об успешных срабатываниях.
func (s *DetectionSubscriber) WithDecisions(store *live.DecisionStore) *DetectionSubscriber {
	s.decisions = store
	return s
}

// WithCaptioning подключает подписи событий зрячей моделью.
func (s *DetectionSubscriber) WithCaptioning(captioner CaptionSink) *DetectionSubscriber {
	s.captioner = captioner
	return s
}

// WithRecognition подключает сопоставление лиц и номеров со справочниками.
// Без него события сохраняются без результата распознавания.
func (s *DetectionSubscriber) WithRecognition(m RecognitionMatcher) *DetectionSubscriber {
	s.recognize = m
	return s
}

// WithNotifier подключает уведомления о событиях.
func (s *DetectionSubscriber) WithNotifier(n Notifier) *DetectionSubscriber {
	s.notifier = n
	return s
}

// WebhookDispatcher рассылает события внешним подписчикам.
//
// Отдельный интерфейс, а не переиспользование Notifier: у вебхуков другой
// получатель и другой полезный груз. Уведомление в мессенджер — это текст
// и вложение для человека, а вебхук — структурированное описание события,
// по которому чужая автоматизация принимает решение и не читает картинку.
// Ответственность за фильтрацию (какие события нужны) лежит на подписчике:
// подписчик не знает про подписки и их настройки.
type WebhookDispatcher interface {
	// Dispatch отправляет событие подходящим подпискам.
	// Вызов не блокирующий: сетевые задержки получателя не должны
	// задерживать обработку следующих детекций.
	Dispatch(ctx context.Context, ev WebhookEvent)
}

// WebhookEvent — событие, как его получает внешний подписчик.
//
// Поля намеренно плоские и с готовыми строками (имя камеры, время в RFC3339):
// принимающая сторона может не знать наших справочников и не обращаться
// повторно к API, чтобы показать уведомление.
type WebhookEvent struct {
	// Type — тип события: detection, access, system.
	Type string
	// ID — идентификатор события в нашей базе.
	ID uuid.UUID
	// CameraID и CameraName описывают источник события.
	CameraID   uuid.UUID
	CameraName string
	// ObjectClass — что обнаружено (person, car, truck...).
	ObjectClass string
	Confidence  float64
	// Time — момент события.
	Time time.Time
	// TriggerType и TriggerDetail — что именно вызвало событие.
	TriggerType   string
	TriggerDetail string
	// MatchType и MatchedName заполнены, если событие
	// сопоставлено со справочником лиц или номеров.
	MatchType   string
	MatchedName string
	// SnapshotURL — путь снимка события относительно API.
	// Пустой, если снимок сохранить не удалось.
	SnapshotURL string
}

// WithWebhooks подключает рассылку событий внешним подписчикам.
func (s *DetectionSubscriber) WithWebhooks(d WebhookDispatcher) *DetectionSubscriber {
	s.webhooks = d
	return s
}

// WithMQTT подключает публикацию событий в MQTT-шину (формат Frigate).
func (s *DetectionSubscriber) WithMQTT(d MQTTDispatcher) *DetectionSubscriber {
	s.mqtt = d
	return s
}

// LiveBroadcaster — шина событий для клиентов реального времени
// (настольный клиент, веб-интерфейс, мобильное приложение).
//
// Интерфейс, а не конкретный хаб: подписчик не должен зависеть от способа
// доставки, а в тестах шину можно заменить записью в память.
type LiveBroadcaster interface {
	// Publish отправляет событие клиентам. Вызов не блокирующий:
	// медленный клиент не должен задерживать обработку детекций.
	Publish(ev live.Event)
}

// WithLive подключает поток событий для клиентов.
func (s *DetectionSubscriber) WithLive(b LiveBroadcaster) *DetectionSubscriber {
	s.live = b
	return s
}

// WithVoiceMatcher подключает голосовую галерею картотеки.
func (s *DetectionSubscriber) WithVoiceMatcher(m VoiceMatcher) *DetectionSubscriber {
	s.voice = m
	return s
}

func (s *DetectionSubscriber) Start(ctx context.Context) error {
	// Подписываемся на все детекции со всех камер
	_, err := s.nc.Subscribe("cameras.*.detection", func(msg *nats.Msg) {
		var ev DetectionEvent
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			log.Warn().Err(err).Str("subject", msg.Subject).Msg("failed to parse detection event")
			return
		}

		if err := s.saveEvent(ctx, &ev); err != nil {
			log.Error().Err(err).Str("camera_id", ev.CameraID).Msg("failed to save detection event")
		}
	})
	if err != nil {
		return err
	}

	log.Info().Msg("detection subscriber started (cameras.*.detection)")

	// Звуковые события идёт отдельным потоком: их порождает не детектор
	// объектов, а классификатор звука (YAMNet), и сохраняются они
	// в свою таблицу audio_events.
	if _, err := s.nc.Subscribe("cameras.*.audio", func(msg *nats.Msg) {
		var ev AudioEventMessage
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			log.Warn().Err(err).Str("subject", msg.Subject).Msg("failed to parse audio event")
			return
		}

		if err := s.saveAudioEvent(ctx, &ev); err != nil {
			log.Error().Err(err).Str("camera_id", ev.CameraID).Msg("failed to save audio event")
		}
	}); err != nil {
		return err
	}

	log.Info().Msg("audio subscriber started (cameras.*.audio)")

	// Живые рамки кадра: их рисует наложение в просмотре. Отдельная тема,
	// потому что частота другая — кадры детекции идут несколько раз в
	// секунду, а события пишутся эпизодами.
	if s.tracks != nil {
		if _, err := s.nc.Subscribe("cameras.*.tracks", s.saveTracks); err != nil {
			return err
		}
		log.Info().Msg("tracks subscriber started (cameras.*.tracks)")
	}

	// Решения детектора: почему объект в кадре не стал событием.
	if s.decisions != nil {
		if _, err := s.nc.Subscribe("cameras.*.decisions", s.saveDecisions); err != nil {
			return err
		}
		log.Info().Msg("decisions subscriber started (cameras.*.decisions)")
	}

	return nil
}

// saveTracks раскладывает рамки кадра по камерам.
//
// Ошибки разбора только пишутся в журнал: рамки — украшение поверх видео,
// и сбой в них не должен влиять ни на события, ни на запись.
// saveDecisions разбирает решения детектора по объектам кадра.
//
// Ошибки только логируются: журнал решений — подсказка оператору, а не
// условие работы детекции, и терять из-за него кадры нельзя.
func (s *DetectionSubscriber) saveDecisions(msg *nats.Msg) {
	var payload struct {
		CameraID  string  `json:"camera_id"`
		Timestamp float64 `json:"ts"`
		Decisions []struct {
			Class    string  `json:"class"`
			TrackID  *int    `json:"track_id"`
			Conf     float64 `json:"conf"`
			Decision string  `json:"decision"`
			Reason   string  `json:"reason"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal(msg.Data, &payload); err != nil {
		log.Debug().Err(err).Msg("решения детектора: не разобраны")
		return
	}
	if payload.CameraID == "" || len(payload.Decisions) == 0 {
		return
	}

	at := time.Now()
	if payload.Timestamp > 0 {
		at = time.UnixMilli(int64(payload.Timestamp * 1000))
	}
	out := make([]live.Decision, 0, len(payload.Decisions))
	for _, d := range payload.Decisions {
		out = append(out, live.Decision{
			CameraID: payload.CameraID,
			Time:     at,
			Class:    d.Class,
			TrackID:  d.TrackID,
			Conf:     d.Conf,
			Decision: d.Decision,
			Reason:   d.Reason,
		})
	}
	s.decisions.Put(payload.CameraID, out)
}

func (s *DetectionSubscriber) saveTracks(msg *nats.Msg) {
	var frame struct {
		CameraID  string  `json:"camera_id"`
		Timestamp float64 `json:"timestamp"`
		FrameW    int     `json:"frame_w"`
		FrameH    int     `json:"frame_h"`
		Boxes     []struct {
			Class   string  `json:"class"`
			TrackID int     `json:"track_id"`
			Conf    float64 `json:"conf"`
			BBox    struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
				W float64 `json:"w"`
				H float64 `json:"h"`
			} `json:"bbox"`
			Text string `json:"text"`
		} `json:"boxes"`
	}
	if err := json.Unmarshal(msg.Data, &frame); err != nil {
		log.Debug().Err(err).Msg("рамки кадра: не разобраны")
		return
	}
	if frame.CameraID == "" || len(frame.Boxes) == 0 {
		return
	}

	boxes := make([]live.TrackBox, 0, len(frame.Boxes))
	for _, box := range frame.Boxes {
		if box.Class == "" {
			continue
		}
		boxes = append(boxes, live.TrackBox{
			Class: box.Class, TrackID: box.TrackID, Conf: box.Conf,
			X: box.BBox.X, Y: box.BBox.Y, W: box.BBox.W, H: box.BBox.H,
			Text: box.Text,
		})
	}
	timestamp := time.Now()
	if frame.Timestamp > 0 {
		timestamp = time.Unix(int64(frame.Timestamp), 0)
	}
	s.tracks.Put(live.TracksSnapshot{
		CameraID: frame.CameraID,
		Time:     timestamp,
		FrameW:   frame.FrameW,
		FrameH:   frame.FrameH,
		Boxes:    boxes,
	})
}

// AudioEventMessage — событие от детектора звука.
type AudioEventMessage struct {
	CameraID    string         `json:"camera_id"`
	Timestamp   float64        `json:"timestamp"`
	EventClass  string         `json:"event_class"`
	Confidence  float32        `json:"confidence"`
	LoudnessDB  float32        `json:"loudness_db"`
	DurationSec float32        `json:"duration_sec"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// voiceEmbedding достаёт вектор говорящего из метаданных события.
//
// После разбора JSON числа приходят float64; float32/int терпим на случай
// события, собранного в коде или в тесте без сериализации.
func voiceEmbedding(meta map[string]any) []float32 {
	if meta == nil {
		return nil
	}
	raw, ok := meta["voice_embedding"].([]any)
	if !ok {
		return nil
	}
	out := make([]float32, 0, len(raw))
	for _, v := range raw {
		switch n := v.(type) {
		case float64:
			out = append(out, float32(n))
		case float32:
			out = append(out, n)
		case int:
			out = append(out, float32(n))
		}
	}
	return out
}

// saveAudioEvent сохраняет найденное звуковое событие.
//
// Проверяем, что камера существует, иначе событие потеряется из-за
// внешнего ключа. Такое возможно, если камеру удалили, пока детектор
// ещё держал её в кэше настроек.
func (s *DetectionSubscriber) saveAudioEvent(ctx context.Context, ev *AudioEventMessage) error {
	cameraID, err := uuid.Parse(ev.CameraID)
	if err != nil {
		return fmt.Errorf("invalid camera id: %w", err)
	}

	var exists bool
	if err := s.db.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM cameras WHERE id = $1)", cameraID,
	).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		log.Debug().Str("camera_id", ev.CameraID).Msg("audio event for unknown camera, skipped")
		return nil
	}

	eventTime := time.Unix(int64(ev.Timestamp), int64((ev.Timestamp-float64(int64(ev.Timestamp)))*1e9))

	// Речь подписываем говорящим: вектор посчитал аудио-конвейер детектора,
	// а галерея голосов живёт здесь. Сам вектор в журнал не попадает --
	// это биометрия, и хранить её в metadata незачем.
	if emb := voiceEmbedding(ev.Metadata); len(emb) > 0 {
		speaker := ""
		if s.voice != nil {
			m := s.voice.MatchVoice(ctx, emb)
			if m.Type != domain.MatchUnknown {
				speaker = m.Name
				ev.Metadata["speaker"] = m.Name
				ev.Metadata["speaker_id"] = m.ID.String()
				ev.Metadata["speaker_type"] = string(m.Type)
			}
		}
		if speaker == "" {
			// Пустая строка, а не отсутствие ключа: «речь была, говорящего
			// не узнали» -- честный факт, и UI отличает его от старых
			// событий, где подписи не было вовсе.
			ev.Metadata["speaker"] = ""
		}
		delete(ev.Metadata, "voice_embedding")
	}

	metadata, _ := json.Marshal(ev.Metadata)

	_, err = s.db.Exec(ctx, `
		INSERT INTO audio_events
			(camera_id, timestamp, event_class, confidence, loudness_db, duration_sec, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, cameraID, eventTime, ev.EventClass, ev.Confidence, ev.LoudnessDB, ev.DurationSec, metadata)
	if err != nil {
		return err
	}

	log.Info().Str("camera_id", ev.CameraID[:8]).Str("class", ev.EventClass).
		Float32("confidence", ev.Confidence).Msg("audio event saved")

	// Звуковые события тоже уведомляют: крик или выстрел ночью оператор
	// должен узнать сразу, а не при разборе архива.
	if s.live != nil {
		// Поток событий: классификатор звука не даёт снимка, поэтому
		// карточка тревоги покажет только класс и уверенность.
		s.live.Publish(live.Event{
			Type:          "audio",
			Time:          eventTime,
			CameraID:      cameraID.String(),
			CameraName:    s.cameraName(ctx, cameraID),
			ObjectClass:   ev.EventClass,
			Confidence:    float64(ev.Confidence),
			TriggerType:   "audio",
			TriggerDetail: ev.EventClass,
		})
	}
	if s.notifier != nil {
		s.notifier.NotifyEvent(ctx, NotificationEvent{
			Type:       "audio",
			CameraID:   cameraID,
			CameraName: s.cameraName(ctx, cameraID),
			Detail:     ev.EventClass,
			Class:      ev.EventClass,
			Confidence: float64(ev.Confidence),
			Time:       eventTime,
		})
	}
	if s.mqtt != nil {
		s.mqtt.PublishAudio(MQTTAudioEvent{
			CameraID:    cameraID,
			CameraName:  s.cameraName(ctx, cameraID),
			Time:        eventTime,
			Class:       ev.EventClass,
			Confidence:  float64(ev.Confidence),
			LoudnessDB:  float64(ev.LoudnessDB),
			DurationSec: float64(ev.DurationSec),
		})
	}
	return nil
}

// frameSize достаёт размер кадра детекции из метаданных события.
//
// Детектор присылает его числами, но после разбора JSON это float64;
// int встречается в тестах и при ручной сборке события. Неизвестный тип
// даёт 0 — наложение тогда не рисуется, а событие сохраняется как обычно:
// размер кадра нужен только для показа рамки.
func frameSize(meta map[string]any) (int, int) {
	num := func(key string) int {
		switch v := meta[key].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return 0
			}
			return int(n)
		default:
			return 0
		}
	}
	return num("frame_w"), num("frame_h")
}

func (s *DetectionSubscriber) saveEvent(ctx context.Context, ev *DetectionEvent) error {
	eventID := uuid.New()
	eventTime := time.Unix(int64(ev.Timestamp), int64((ev.Timestamp-float64(int64(ev.Timestamp)))*1e9))

	cameraID, err := uuid.Parse(ev.CameraID)
	if err != nil {
		log.Warn().Str("raw_id", ev.CameraID).Msg("invalid camera UUID, skipping")
		return nil
	}

	// Снимок сохраняем до вставки, чтобы путь попал в ту же запись.
	snapshotPath := ""
	// Кадр для подписи: тот же JPEG, что уходит в хранилище. Держим его
	// отдельно, потому что хранилище может быть недоступно, а описать
	// кадр всё равно полезно. Он же нужен MQTT-шине: снимок события
	// публикуется в топик объекта.
	var captionJPEG []byte
	if ev.SnapshotJPEG != "" {
		data, decErr := base64.StdEncoding.DecodeString(ev.SnapshotJPEG)
		if decErr != nil {
			log.Warn().Err(decErr).Str("camera_id", ev.CameraID[:8]).
				Msg("не удалось декодировать снимок события")
		} else {
			captionJPEG = data
			if s.storage != nil {
				path, saveErr := s.storage.SaveSnapshot(ctx, cameraID, eventTime, ev.ObjectClass, data)
				if saveErr != nil {
					// Ошибка хранилища не должна терять само событие —
					// сохраняем детекцию без картинки.
					log.Error().Err(saveErr).Str("camera_id", ev.CameraID[:8]).
						Msg("не удалось сохранить снимок события")
				} else {
					snapshotPath = path
				}
			}
		}
	}

	bboxJSON, _ := json.Marshal(ev.BBox)
	metaJSON, _ := json.Marshal(ev.Metadata)

	// Сопоставление со справочниками: лицо — по эмбеддингу, номер — по тексту.
	// Результат кладём в отдельные колонки, чтобы по ним можно было фильтровать
	// в интерфейсе (поиск по JSONB заметно медленнее).
	match := s.matchEvent(ctx, ev)

	// Определяем, что именно вызвало событие: это попадёт в запись архива,
	// чтобы потом было понятно, почему она появилась.
	//
	// Триггеров может быть несколько (человек + лицо + номер): в журнал
	// пишутся все, а главный используется уведомлениями и вебхуками.
	triggers := s.triggersFor(ev, match)
	trigger, detail := domain.TriggerObject, ev.ObjectClass
	if len(triggers) > 0 {
		trigger, detail = triggers[0].Type, triggers[0].Detail
	}
	triggersJSON, _ := json.Marshal(triggers)

	_, err = s.db.Exec(ctx, `
		INSERT INTO detection_events (id, camera_id, timestamp, object_class, confidence, bbox, track_id, snapshot_path, metadata, match_type, matched_id, matched_name, triggers)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`, eventID, cameraID, eventTime, ev.ObjectClass, ev.Confidence, bboxJSON, ev.TrackID,
		nullIfEmpty(snapshotPath), metaJSON, string(match.Type),
		nullIfZeroUUID(match.ID), nullIfEmpty(match.Name), triggersJSON)

	if err != nil {
		return err
	}

	// Признаки для точного поиска — отдельными строками. Ошибка не должна
	// терять событие: поиск по признакам дополнительный, а детекция — нет.
	saveAttributes(ctx, s.db, eventID, ev.Metadata, match.Name)

	// Вектор лица сохраняем отдельно: без него нельзя ни показать
	// неопознанные лица, ни назвать человека задним числом.
	if ev.RecognizeFace != nil && len(ev.RecognizeFace.Embedding) > 0 {
		saveFaceEmbedding(ctx, s.db, eventID, cameraID, eventTime, ev.RecognizeFace.Embedding)
	}
	if s.captioner != nil {
		s.captioner.Submit(eventID, cameraID.String(), captionJPEG)
	}

	// Вектор события для поиска по смыслу. Ошибка здесь не должна терять
	// событие: поиск по картинке — дополнительная возможность, а не
	// условие сохранения детекции.
	if len(ev.Embedding) > 0 {
		if embErr := saveEmbedding(ctx, s.db, eventID, ev.EmbeddingModel, ev.Embedding); embErr != nil {
			log.Warn().Err(embErr).Str("camera_id", ev.CameraID[:8]).
				Msg("не удалось сохранить вектор события")
		}
	}

	log.Debug().
		Str("camera_id", ev.CameraID[:8]).
		Str("class", ev.ObjectClass).
		Float64("conf", ev.Confidence).
		Bool("snapshot", snapshotPath != "").
		Str("match", string(match.Type)).
		Msg("detection saved")

	// Запись видео по событию: менеджер сам реши́т, включена ли она для камеры.
	// Вызов асинхронный — сборка клипа ждёт постбуфер и не должна
	// задерживать обработку следующих событий.
	if s.recorder != nil {
		if full, ok := s.recorder.(EventTriggersRecorder); ok {
			go full.HandleEventTriggers(context.Background(), cameraID, eventTime, triggers)
		} else {
			go s.recorder.HandleEvent(context.Background(), cameraID, eventTime, trigger, detail)
		}
	}

	// Имя камеры нужно двум получателям — вебхуку и потоку событий для
	// клиентов. Запрашиваем один раз: это обращение к базе на каждое
	// событие, а детекций при движении бывает много.
	cameraName := s.cameraName(ctx, cameraID)

	// Сохранённые поиски: «сообщи, если появится красная машина».
	//
	// Проверяем после того, как событие сохранено: уведомление должно
	// ссылаться на существующую запись, иначе открыть её из сообщения
	// будет нечем. Ошибка проверки не влияет на сохранение события.
	if s.savedSearch != nil {
		color, _ := ev.Metadata["color"].(string)
		for _, hit := range s.savedSearch.MatchEvent(cameraID, ev.ObjectClass, color, string(trigger), ev.Embedding, ev.EmbeddingModel) {
			if s.notifier != nil {
				s.notifier.NotifyEvent(context.Background(), NotificationEvent{
					// Отдельный тип: получатель должен отличать «сработку
					// детектора» от «совпадение с моим поиском».
					Type:       "saved_search",
					CameraID:   cameraID,
					CameraName: cameraName,
					Detail:     hit.Name,
					Class:      ev.ObjectClass,
					Confidence: ev.Confidence,
					Time:       eventTime,
					Snapshot:   SnapshotFromBase64(ev.SnapshotJPEG),
				})
			}
			s.savedSearch.MarkTriggered(context.Background(), hit.ID)
			log.Debug().Str("saved_search", hit.Name).Str("class", ev.ObjectClass).
				Msg("событие совпало с сохранённым поиском")
		}
	}

	// Задачи наблюдения: «сообщи, если увидишь номер 132». Проверяем после
	// сохранения и после сохранённых поисков: подписка ссылается на уже
	// существующее событие, и доставка идёт конкретному человеку.
	if s.watch != nil {
		watchTriggers := make([]WatchTrigger, 0, len(triggers))
		for _, tr := range triggers {
			watchTriggers = append(watchTriggers, WatchTrigger{
				Type:   string(tr.Type),
				Detail: tr.Detail,
			})
		}
		color, _ := ev.Metadata["color"].(string)
		plateText := ""
		if ev.RecognizePlate != nil {
			plateText = ev.RecognizePlate.Text
		}
		s.watch.Observe(context.Background(), WatchEvent{
			EventID:        eventID,
			CameraID:       cameraID,
			CameraName:     cameraName,
			ObjectClass:    ev.ObjectClass,
			Color:          color,
			Kind:           string(trigger),
			TriggerType:    string(trigger),
			TriggerDetail:  detail,
			MatchedName:    match.Name,
			MatchedID:      match.ID,
			MatchType:      string(match.Type),
			PlateText:      plateText,
			Triggers:       watchTriggers,
			Embedding:      ev.Embedding,
			EmbeddingModel: ev.EmbeddingModel,
			Time:           eventTime,
			Snapshot:       SnapshotFromBase64(ev.SnapshotJPEG),
		})
	}

	// Уведомление о событии. Снимок передаём уже декодированным: для
	// уведомления нужны байты JPEG, а не путь в хранилище.
	if s.notifier != nil {
		s.notifier.NotifyEvent(context.Background(), NotificationEvent{
			Type:       string(trigger),
			CameraID:   cameraID,
			CameraName: cameraName,
			Detail:     detail,
			Class:      ev.ObjectClass,
			Confidence: ev.Confidence,
			Time:       eventTime,
			Snapshot:   SnapshotFromBase64(ev.SnapshotJPEG),
		})
	}

	// Снимок и его адрес нужны и вебхуку, и потоку событий.
	snapshotURL := ""
	if snapshotPath != "" {
		snapshotURL = "/api/v1/events/" + eventID.String() + "/snapshot"
	}

	// Событие операторам — сразу после сохранения: тревога должна появиться
	// на стене в тот же момент, когда о ней можно спросить архив.
	if s.live != nil {
		// Размер кадра нужен клиентам для наложения: рамка задана в
		// пикселях кадра детекции, а картинка на экране — другого
		// размера. Без него координаты не перевести в доли кадра.
		frameW, frameH := frameSize(ev.Metadata)
		s.live.Publish(live.Event{
			Type:          "detection",
			Time:          eventTime,
			EventID:       eventID.String(),
			CameraID:      cameraID.String(),
			CameraName:    cameraName,
			ObjectClass:   ev.ObjectClass,
			Confidence:    ev.Confidence,
			BBox:          ev.BBox,
			FrameW:        frameW,
			FrameH:        frameH,
			TriggerType:   string(trigger),
			TriggerDetail: detail,
			MatchedName:   match.Name,
			SnapshotURL:   snapshotURL,
		})
	}
	// Рассылка внешним подписчикам — сразу после сохранения, а не вместе
	// с уведомлением: умный дом ждёт событие мгновенно, и задерживать его
	// сборкой клипа или отправкой в мессенджер нельзя. Имя камеры берём
	// уже полученным — это лишний запрос к базе на каждое событие.
	if s.webhooks != nil {
		s.webhooks.Dispatch(context.Background(), WebhookEvent{
			Type:          "detection",
			ID:            eventID,
			CameraID:      cameraID,
			CameraName:    cameraName,
			ObjectClass:   ev.ObjectClass,
			Confidence:    ev.Confidence,
			Time:          eventTime,
			TriggerType:   string(trigger),
			TriggerDetail: detail,
			MatchType:     string(match.Type),
			MatchedName:   match.Name,
			SnapshotURL:   snapshotURL,
		})
	}

	// MQTT-шина: то же событие в формате Frigate. Отдельно от вебхуков:
	// у вебхука адресный получатель и фильтры подписки, у MQTT — общая
	// шина для умного дома. Публикация неблокирующая.
	if s.mqtt != nil {
		s.mqtt.PublishDetection(detectionMQTTEvent(ev, eventID, cameraID, cameraName,
			eventTime, match, trigger, detail, captionJPEG))
	}

	return nil
}

// cameraName возвращает имя камеры для текста уведомления.
//
// Ошибку запроса только логируем: имя нужно лишь для читаемости
// сообщения, и сбой запроса не должен отменять само уведомление.
func (s *DetectionSubscriber) cameraName(ctx context.Context, cameraID uuid.UUID) string {
	var name string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(name, '') FROM cameras WHERE id = $1`, cameraID,
	).Scan(&name); err != nil {
		return "камера " + cameraID.String()[:8]
	}
	if name == "" {
		return "камера " + cameraID.String()[:8]
	}
	return name
}

// SnapshotFromBase64 декодирует снимок, пришедший от детектора.
//
// Детектор присылает JPEG в base64. Ошибка декодирования не должна
// ломать событие — в этом случае уведомление уйдёт без картинки.
func SnapshotFromBase64(raw string) []byte {
	if raw == "" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		log.Debug().Err(err).Msg("снимок события не декодирован — уведомление уйдёт без него")
		return nil
	}
	return data
}

// matchEvent сопоставляет событие со справочниками лиц и номеров.
// Проверяется сначала номер (он однозначнее), затем лицо.
func (s *DetectionSubscriber) matchEvent(ctx context.Context, ev *DetectionEvent) domain.MatchResult {
	if s.recognize == nil {
		return domain.MatchResult{Type: domain.MatchUnknown}
	}
	if ev.RecognizePlate != nil && ev.RecognizePlate.Text != "" {
		if res := s.recognize.MatchPlate(ctx, ev.RecognizePlate.Text); res.Type != domain.MatchUnknown {
			return res
		}
	}
	if ev.RecognizeFace != nil && len(ev.RecognizeFace.Embedding) > 0 {
		if res := s.recognize.MatchFace(ctx, ev.RecognizeFace.Embedding); res.Type != domain.MatchUnknown {
			return res
		}
	}
	return domain.MatchResult{Type: domain.MatchUnknown}
}

// triggersFor собирает ВСЕ причины срабатывания события, от важной к общей.
//
// Один кадр часто даёт несколько триггеров сразу: человек (object), его лицо
// (face) и номер машины (plate), на которой он приехал. Раньше в запись
// попадал только первый по приоритету, и журнал терял остальные — по событию
// нельзя было понять, что в кадре было ещё и лицо.
//
// Порядок задаёт важность для оператора и поиска: номер и лицо важнее
// пересечения линии, а пересечение важнее общего класса объекта. Первый
// элемент остаётся «главным» триггером для уведомлений, вебхуков и
// trigger_type — так старые получатели видят то же, что и раньше.
func (s *DetectionSubscriber) triggersFor(ev *DetectionEvent,
	match domain.MatchResult) []domain.EventTrigger {

	out := make([]domain.EventTrigger, 0, 4)
	add := func(t domain.TriggerType, detail string) {
		for _, existing := range out {
			if existing.Type == t && existing.Detail == detail {
				return
			}
		}
		out = append(out, domain.EventTrigger{Type: t, Detail: detail})
	}

	// Справочник отвечает по одному срабатыванию: если в кадре и номер, и
	// лицо, совпадение относится к номеру — его проверяют первым.
	matchedPlate := match.Type != domain.MatchUnknown && ev.RecognizePlate != nil
	matchedFace := match.Type != domain.MatchUnknown && !matchedPlate &&
		ev.RecognizeFace != nil

	if ev.RecognizePlate != nil && ev.RecognizePlate.Text != "" {
		switch {
		case matchedPlate && match.Type == domain.MatchBlocked && match.Name != "":
			add(domain.TriggerPlate, "заблокирован: "+match.Name)
		case matchedPlate && match.Name != "":
			add(domain.TriggerPlate, match.Name)
		default:
			// Номер без записи в справочнике — всё равно триггер: оператор
			// должен видеть, что камера прочитала номер.
			add(domain.TriggerPlate, "неизвестный: "+ev.RecognizePlate.Text)
		}
	}

	if ev.RecognizeFace != nil {
		switch {
		case matchedFace && match.Type == domain.MatchBlocked && match.Name != "":
			add(domain.TriggerFace, "заблокирован: "+match.Name)
		case matchedFace && match.Name != "":
			add(domain.TriggerFace, match.Name)
		default:
			add(domain.TriggerFace, "неизвестное лицо")
		}
	}

	// Пересечение линии: детектор помечает это в метаданных.
	if ev.Metadata != nil {
		if crossing, ok := ev.Metadata["crossing"].(string); ok && crossing != "" {
			add(domain.TriggerLine, ev.ObjectClass+" ("+crossing+")")
		}
	}

	if ev.ObjectClass != "" {
		add(domain.TriggerObject, ev.ObjectClass)
	}

	return out
}

// triggerFor — главный триггер события: первый из массива.
//
// Оставлен для уведомлений, вебхуков и trigger_type: получателю нужна одна
// причина, а полный список лежит в triggers.
func (s *DetectionSubscriber) triggerFor(ev *DetectionEvent,
	match domain.MatchResult) (domain.TriggerType, string) {

	triggers := s.triggersFor(ev, match)
	if len(triggers) == 0 {
		return domain.TriggerObject, ev.ObjectClass
	}
	return triggers[0].Type, triggers[0].Detail
}

// nullIfZeroUUID возвращает nil для пустого UUID: в БД попадёт NULL.
func nullIfZeroUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// nullIfEmpty возвращает nil для пустой строки, чтобы в БД попал NULL,
// а не пустая строка — так проще отличать «нет снимка» от «снимок есть».
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *DetectionSubscriber) Close() {
	if s.nc != nil {
		s.nc.Close()
	}
}

// attributeNames — признаки, которые поиск умеет фильтровать.
//
// Список фиксирован намеренно: имя атрибута — часть схемы поиска, а не
// произвольный ключ из метаданных. Новый признак добавляется здесь и в
// разборе запроса, но не появляется сам собой из чужого JSON.
var attributeNames = []string{"color", "color_top", "color_bottom", "plate_text"}

// saveAttributes сохраняет признаки события для точного поиска по архиву.
//
// Уверенность для цвета — доля площади кадра: по ней можно отсечь мелкие
// объекты, у которых цвет ненадёжен. Для остальных признаков она пустая.
func saveAttributes(ctx context.Context, db *pgxpool.Pool, eventID uuid.UUID,
	meta map[string]any, matchedName string) {
	values := make(map[string]string, len(attributeNames)+1)
	for _, name := range attributeNames {
		raw, ok := meta[name]
		if !ok {
			continue
		}
		text, ok := raw.(string)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		values[name] = strings.TrimSpace(text)
	}
	if matchedName != "" {
		values["matched_name"] = matchedName
	}
	if len(values) == 0 {
		return
	}

	names := make([]string, 0, len(values))
	vals := make([]string, 0, len(values))
	for name, value := range values {
		names = append(names, name)
		vals = append(vals, value)
	}

	// Один запрос на все пары: атрибутов единицы, а отдельный INSERT на
	// каждый удвоил бы число обращений к базе на каждом событии.
	if _, err := db.Exec(ctx, `
		INSERT INTO event_attributes (event_id, name, value, source)
		SELECT $1, unnest($2::text[]), unnest($3::text[]), 'detector'
		ON CONFLICT (event_id, name) DO NOTHING
	`, eventID, names, vals); err != nil {
		log.Warn().Err(err).Str("camera_id", eventID.String()[:8]).
			Msg("не удалось сохранить признаки события")
	}
}

// saveFaceEmbedding сохраняет вектор лица события.
//
// Ошибка не должна терять событие: лицо могли распознать и без вектора,
// а «неопознанные» — дополнительная возможность разбора, а не детекция.
func saveFaceEmbedding(ctx context.Context, db *pgxpool.Pool, eventID, cameraID uuid.UUID,
	eventTime time.Time, embedding []float32) {
	if _, err := db.Exec(ctx, `
		INSERT INTO event_faces (event_id, camera_id, timestamp, embedding)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (event_id) DO NOTHING
	`, eventID, cameraID, eventTime, embedding); err != nil {
		log.Warn().Err(err).Str("event_id", eventID.String()[:8]).
			Msg("не удалось сохранить вектор лица события")
	}
}

// saveEmbedding сохраняет вектор события для поиска по смыслу.
//
// Вектор пишется отдельной таблицей: он нужен только поиску по картинке,
// а события читают списки и шкала — лишние 2 КБ в каждой строке им ни к чему.
// Конфликт по (event_id, model) игнорируется: повторная доставка того же
// события не должна падать.
func saveEmbedding(ctx context.Context, db *pgxpool.Pool, eventID uuid.UUID,
	model string, vec []float32) error {
	if model == "" {
		// Модель не передана — подписываем векторы общим именем, чтобы они
		// хотя бы не смешивались с будущими именованными.
		model = "clip"
	}

	// Вектор пишется в обе колонки сразу. pgvector нужен поиску (индекс и
	// косинус в базе), bytea — откату на прежнюю версию и установкам без
	// расширения: они читают старую колонку и о новой не знают.
	if len(vec) == vectorDim && pgVectorAvailable(ctx, db) {
		_, err := db.Exec(ctx, `
			INSERT INTO event_embeddings (event_id, model, dim, vector, vec)
			VALUES ($1, $2, $3, $4, $5::vector)
			ON CONFLICT (event_id, model) DO NOTHING
		`, eventID, model, len(vec), vector.Encode(vec), vector.Format(vec))
		if err == nil {
			return nil
		}
		// Ошибка pgvector не должна терять событие: байтовый вариант
		// остаётся рабочим, а поиск переключится на память.
		log.Warn().Err(err).Msg("не удалось записать вектор в pgvector, пишу только bytea")
	}

	_, err := db.Exec(ctx, `
		INSERT INTO event_embeddings (event_id, model, dim, vector)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (event_id, model) DO NOTHING
	`, eventID, model, len(vec), vector.Encode(vec))
	return err
}

// vectorDim — размерность вектора модели ViT-B-32.
//
// Колонка pgvector объявлена как vector(512). Вектор другой длины в неё не
// вставится, поэтому такие модели продолжают писать только bytea, а не
// роняют сохранение события.
const vectorDim = 512

var (
	pgVectorOnce sync.Once
	pgVectorOK   bool
)

// pgVectorAvailable сообщает, есть ли в базе колонка pgvector.
//
// Проверяем один раз за жизнь процесса: колонка появляется миграцией при
// старте, а база может быть ещё не переведена на образ с расширением —
// тогда INSERT с vec падал бы на каждом событии.
func pgVectorAvailable(ctx context.Context, db *pgxpool.Pool) bool {
	pgVectorOnce.Do(func() {
		var exists bool
		err := db.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'event_embeddings' AND column_name = 'vec'
			)`).Scan(&exists)
		if err != nil {
			log.Warn().Err(err).Msg("не удалось проверить колонку pgvector")
			return
		}
		pgVectorOK = exists
		if exists {
			log.Info().Msg("векторы событий пишутся в pgvector")
		}
	})
	return pgVectorOK
}
