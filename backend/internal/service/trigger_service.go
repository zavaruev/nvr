package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
	"github.com/rs/zerolog/log"
)

// Внешние сигналы охраны: «открылись ворота», «сработал шлейф», событие из
// Home Assistant. Сигнал приходит от чужой системы и должен попасть в архив
// как событие с причиной «внешний сигнал» — вместе с клипом камеры.
//
// Зачем через тот же канал, что и детекция. Событие проходит один путь:
// сохранение, лента, уведомления, вебхуки, MQTT, задачи наблюдения. Если
// завести отдельную ветку, половина подписчиков про внешние сигналы не
// узнает — и это выяснится в самый неподходящий момент.

// ErrTriggerUnknown — источника с таким кодом нет.
var ErrTriggerUnknown = errors.New("источник сигналов не найден")

// ErrTriggerDisabled — источник выключен или у него нет секрета.
var ErrTriggerDisabled = errors.New("источник сигналов выключен")

// TriggerSource — настроенный источник внешних сигналов.
type TriggerSource struct {
	ID   uuid.UUID `json:"id"`
	Code string    `json:"code"`
	Name string    `json:"name"`
	// HasSecret — секрет заведён. Сам секрет наружу не отдаём: он нужен
	// только тому, кто настраивает источник, и при создании показывается
	// один раз.
	HasSecret bool        `json:"has_secret"`
	Keys      []string    `json:"keys"`
	CameraIDs []uuid.UUID `json:"camera_ids"`
	PreSec    int         `json:"pre_sec"`
	PostSec   int         `json:"post_sec"`
	Active    bool        `json:"active"`
	CreatedAt time.Time   `json:"created_at"`
	LastAt    *time.Time  `json:"last_at,omitempty"`
	Count     int64       `json:"count"`
	// Secret показывается только в ответе на создание источника.
	Secret string `json:"secret,omitempty"`
}

// TriggerSourceRequest — создание и правка источника.
type TriggerSourceRequest struct {
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Secret    string      `json:"secret"`
	Keys      []string    `json:"keys"`
	CameraIDs []uuid.UUID `json:"camera_ids"`
	PreSec    int         `json:"pre_sec"`
	PostSec   int         `json:"post_sec"`
	Active    *bool       `json:"active"`
}

// TriggerInput — принятый сигнал.
type TriggerInput struct {
	// Key — что именно произошло: gate_open, fence_1.
	Key string `json:"key"`
	// Note — человеческое описание для ленты событий.
	Note string `json:"note"`
	// CameraIDs — переопределить камеры источника (необязательно).
	CameraIDs []uuid.UUID `json:"camera_ids"`
	// At — время события у источника. Ноль — считаем «сейчас».
	At time.Time `json:"at"`
}

// TriggerResult — итог приёма.
type TriggerResult struct {
	// Accepted — сигнал принят впервые.
	Accepted bool `json:"accepted"`
	// Duplicate — такой сигнал уже был (тот же источник, ключ и время).
	Duplicate bool `json:"duplicate"`
	// EventIDs — события, созданные в архиве (по одному на камеру).
	EventIDs []uuid.UUID `json:"event_ids"`
	// Cameras — сколько камер поставлено на запись.
	Cameras int `json:"cameras"`
}

// TriggerService принимает внешние сигналы и превращает их в события архива.
type TriggerService struct {
	db *pgxpool.Pool
	// publish публикует событие в тот же канал, что и детекция.
	publish func(cameraID uuid.UUID, payload []byte)
	// record запускает запись клипа по внешнему сигналу.
	record func(ctx context.Context, cameraID uuid.UUID, at time.Time, preSec, postSec int, detail string)
	// frame снимает кадр с камеры в момент сигнала.
	//
	// Зачем: у внешнего сигнала нет детекции, а значит и кадра, — событие
	// в ленте оставалось без картинки, и понять, что было у ворот, можно
	// было только открыв клип. Кадр снимается с каждой камеры источника.
	frame func(ctx context.Context, cameraID uuid.UUID) ([]byte, error)
}

// NewTriggerService создаёт сервис приёма сигналов.
func NewTriggerService(db *pgxpool.Pool) *TriggerService {
	return &TriggerService{db: db}
}

// WithPublisher подключает публикацию события в NATS.
func (s *TriggerService) WithPublisher(fn func(cameraID uuid.UUID, payload []byte)) *TriggerService {
	s.publish = fn
	return s
}

// WithRecorder подключает запись клипа.
func (s *TriggerService) WithRecorder(fn func(ctx context.Context, cameraID uuid.UUID, at time.Time, preSec, postSec int, detail string)) *TriggerService {
	s.record = fn
	return s
}

// WithFrameGrabber подключает съёмку кадра по внешнему сигналу.
func (s *TriggerService) WithFrameGrabber(fn func(ctx context.Context, cameraID uuid.UUID) ([]byte, error)) *TriggerService {
	s.frame = fn
	return s
}

// Sources возвращает источники (секреты не отдаются).
func (s *TriggerService) Sources(ctx context.Context) ([]TriggerSource, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, code, name, secret <> '', keys, camera_ids, pre_sec, post_sec,
		       active, created_at, last_at, count
		FROM trigger_sources ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TriggerSource, 0, 4)
	for rows.Next() {
		var t TriggerSource
		if err := rows.Scan(&t.ID, &t.Code, &t.Name, &t.HasSecret, &t.Keys,
			&t.CameraIDs, &t.PreSec, &t.PostSec, &t.Active, &t.CreatedAt,
			&t.LastAt, &t.Count); err != nil {
			return nil, err
		}
		if t.Keys == nil {
			t.Keys = []string{}
		}
		if t.CameraIDs == nil {
			t.CameraIDs = []uuid.UUID{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// sourceByCode отдаёт источник вместе с секретом — только для проверки подписи.
func (s *TriggerService) sourceByCode(ctx context.Context, code string) (TriggerSource, string, error) {
	var t TriggerSource
	var secret string
	err := s.db.QueryRow(ctx, `
		SELECT id, code, name, secret, keys, camera_ids, pre_sec, post_sec,
		       active, created_at, last_at, count
		FROM trigger_sources WHERE code = $1`, code).
		Scan(&t.ID, &t.Code, &t.Name, &secret, &t.Keys, &t.CameraIDs,
			&t.PreSec, &t.PostSec, &t.Active, &t.CreatedAt, &t.LastAt, &t.Count)
	if err != nil {
		if err == pgx.ErrNoRows {
			return TriggerSource{}, "", ErrTriggerUnknown
		}
		return TriggerSource{}, "", err
	}
	t.HasSecret = secret != ""
	t.Secret = secret
	return t, secret, nil
}

// SaveSource создаёт или правит источник.
//
// Секрет при создании генерируется сам, если не задан: пустой секрет
// означает «приём запрещён», и заводить источник без секрета по умолчанию
// опасно — его бы просто забыли задать.
func (s *TriggerService) SaveSource(ctx context.Context, code string, req TriggerSourceRequest) (TriggerSource, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		code = SecurityCode(req.Name)
	}
	if strings.TrimSpace(req.Name) == "" {
		return TriggerSource{}, fmt.Errorf("у источника должно быть название")
	}

	active := true
	if req.Active != nil {
		active = *req.Active
	}
	pre := req.PreSec
	if pre < 0 {
		pre = 0
	}
	post := req.PostSec
	if post <= 0 {
		post = 30
	}
	keys := req.Keys
	if keys == nil {
		keys = []string{}
	}
	cams := req.CameraIDs
	if cams == nil {
		cams = []uuid.UUID{}
	}

	existing, secret, err := s.sourceByCode(ctx, code)
	generated := ""
	switch {
	case errors.Is(err, ErrTriggerUnknown):
		generated = req.Secret
		if generated == "" {
			generated = randomSecret()
		}
		_, err = s.db.Exec(ctx, `
			INSERT INTO trigger_sources
				(code, name, secret, keys, camera_ids, pre_sec, post_sec, active)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			code, strings.TrimSpace(req.Name), generated, keys, cams, pre, post, active)
		if err != nil {
			return TriggerSource{}, err
		}
	case err != nil:
		return TriggerSource{}, err
	default:
		// Секрет меняется только если его прислали: иначе правка названия
		// молча отключила бы интеграцию, которая уже работает.
		newSecret := secret
		if strings.TrimSpace(req.Secret) != "" {
			newSecret = req.Secret
			generated = req.Secret
		}
		_, err = s.db.Exec(ctx, `
			UPDATE trigger_sources
			SET name = $2, secret = $3, keys = $4, camera_ids = $5,
			    pre_sec = $6, post_sec = $7, active = $8
			WHERE code = $1`,
			code, strings.TrimSpace(req.Name), newSecret, keys, cams, pre, post, active)
		if err != nil {
			return TriggerSource{}, err
		}
		_ = existing
	}

	saved, _, err := s.sourceByCode(ctx, code)
	if err != nil {
		return TriggerSource{}, err
	}
	// Секрет показываем один раз — при создании или смене. Иначе его
	// пришлось бы хранить в открытом виде в интерфейсе.
	saved.Secret = generated
	return saved, nil
}

// DeleteSource удаляет источник.
func (s *TriggerService) DeleteSource(ctx context.Context, code string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM trigger_sources WHERE code = $1`, code)
	return err
}

// VerifySignature проверяет подпись тела запроса.
//
// HMAC-SHA256 по сырому телу: та же схема, что у исходящих вебхуков. Одна
// схема на оба направления — меньше шансов, что при настройке перепутают,
// какие заголовки куда.
func (s *TriggerService) VerifySignature(ctx context.Context, code string, body []byte, header string) error {
	_, secret, err := s.sourceByCode(ctx, code)
	if err != nil {
		return err
	}
	if secret == "" {
		return ErrTriggerDisabled
	}
	sig := strings.TrimSpace(header)
	sig = strings.TrimPrefix(sig, "sha256=")
	if sig == "" {
		return errors.New("нет подписи запроса")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
		return errors.New("подпись запроса не совпала")
	}
	return nil
}

// Accept принимает сигнал и превращает его в события архива.
func (s *TriggerService) Accept(ctx context.Context, code string, in TriggerInput) (TriggerResult, error) {
	src, _, err := s.sourceByCode(ctx, code)
	if err != nil {
		return TriggerResult{}, err
	}
	if !src.Active {
		return TriggerResult{}, ErrTriggerDisabled
	}

	in.Key = strings.TrimSpace(in.Key)
	if in.Key == "" {
		return TriggerResult{}, fmt.Errorf("не указан ключ сигнала (key)")
	}
	// Ограничение списка ключей: опечатка или чужая система не должны
	// создавать произвольные события в архиве.
	if len(src.Keys) > 0 && !hasTriggerKey(src.Keys, in.Key) {
		return TriggerResult{}, fmt.Errorf("ключ %q не разрешён для источника %q", in.Key, code)
	}

	at := in.At
	// Явное время важно для идемпотентности: реле может прислать один и тот
	// же сигнал дважды с одинаковым временем, и второе событие было бы
	// ложным. Если время не передано, защищаемся окном по времени приёма.
	explicitAt := !in.At.IsZero()
	if !explicitAt {
		at = time.Now()
	}
	// Секундная точность: реле и HA присылают время без микросекунд.
	at = at.Truncate(time.Second)

	cameras := in.CameraIDs
	if len(cameras) == 0 {
		cameras = src.CameraIDs
	}
	if len(cameras) == 0 {
		return TriggerResult{}, fmt.Errorf("у источника %q не заданы камеры", code)
	}

	note := strings.TrimSpace(in.Note)
	if note == "" {
		note = src.Name + ": " + in.Key
	}

	// Идемпотентность: тот же (источник, ключ, время) — тот же сигнал.
	var exists bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM trigger_events
		              WHERE source = $1 AND key = $2 AND at = $3)`,
		code, in.Key, at).Scan(&exists); err != nil {
		return TriggerResult{}, err
	}
	if !exists && !explicitAt {
		// Без времени от источника повторы приходят с разными отметками.
		// Окно в десять секунд ловит дребезг реле, но не мешает настоящим
		// повторным открытиям (человек не открывает ворота дважды за десять
		// секунд, а реле дребезжит именно так).
		if err := s.db.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM trigger_events
			              WHERE source = $1 AND key = $2
			                AND received_at > now() - interval '10 seconds')`,
			code, in.Key).Scan(&exists); err != nil {
			return TriggerResult{}, err
		}
	}
	if exists {
		log.Info().Str("source", code).Str("key", in.Key).
			Msg("внешний сигнал: повтор, событие не создаётся")
		return TriggerResult{Duplicate: true}, nil
	}

	// Кадры снимаем до публикации и параллельно: событие с картинкой
	// полезнее, чем событие на секунду раньше. Если камера не ответила за
	// отведённое время, событие всё равно уходит — без снимка.
	frames := s.grabFrames(ctx, cameras)

	eventIDs := make([]uuid.UUID, 0, len(cameras))
	for _, cameraID := range cameras {
		eventID := uuid.New()
		payload := map[string]any{
			"camera_id":    cameraID.String(),
			"timestamp":    float64(at.UnixNano()) / 1e9,
			"object_class": domain.ObjectClassExternal,
			// Уверенность условная: сигнал пришёл от системы, а не от
			// модели, и сомневаться в нём не в чем.
			"confidence": 1.0,
			"metadata": map[string]any{
				"external_source": code,
				"external_key":    in.Key,
				"external_note":   note,
			},
		}
		if data := frames[cameraID]; len(data) > 0 {
			payload["snapshot_jpeg"] = base64.StdEncoding.EncodeToString(data)
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return TriggerResult{}, err
		}
		if s.publish != nil {
			s.publish(cameraID, raw)
		}
		if s.record != nil {
			s.record(ctx, cameraID, at, src.PreSec, src.PostSec, note)
		}
		eventIDs = append(eventIDs, eventID)
	}

	// Журнал пишем после публикации: если публикация не удалась, сигнал
	// лучше принять повторно, чем потерять.
	if _, err := s.db.Exec(ctx, `
		INSERT INTO trigger_events (source, key, note, at, cameras)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (source, key, at) DO NOTHING`,
		code, in.Key, note, at, len(cameras)); err != nil {
		return TriggerResult{}, err
	}
	if _, err := s.db.Exec(ctx, `
		UPDATE trigger_sources SET last_at = $2, count = count + 1
		WHERE code = $1`, code, at); err != nil {
		log.Warn().Err(err).Str("source", code).Msg("внешний сигнал: не удалось обновить счётчик")
	}

	log.Info().Str("source", code).Str("key", in.Key).Int("cameras", len(cameras)).
		Str("note", note).Msg("внешний сигнал принят")
	return TriggerResult{Accepted: true, EventIDs: eventIDs, Cameras: len(cameras)}, nil
}

// grabFrames снимает кадр с каждой камеры источника.
//
// Параллельно и с общим сроком: две камеры, снимаемые по очереди, задержали
// бы ответ отправителю вдвое. Срок короткий — сигнал важнее картинки, и
// лучше событие без снимка, чем ответ через полминуты.
func (s *TriggerService) grabFrames(ctx context.Context, cameras []uuid.UUID) map[uuid.UUID][]byte {
	out := make(map[uuid.UUID][]byte, len(cameras))
	if s.frame == nil || len(cameras) == 0 {
		return out
	}

	grabCtx, cancel := context.WithTimeout(ctx, frameGrabTimeout)
	defer cancel()

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, cameraID := range cameras {
		wg.Add(1)
		go func(id uuid.UUID) {
			defer wg.Done()
			data, err := s.frame(grabCtx, id)
			if err != nil {
				log.Warn().Err(err).Str("camera_id", id.String()[:8]).
					Msg("внешний сигнал: кадр не снят")
				return
			}
			if len(data) == 0 {
				return
			}
			mu.Lock()
			out[id] = data
			mu.Unlock()
		}(cameraID)
	}
	wg.Wait()
	return out
}

// frameGrabTimeout — сколько ждём кадр с камеры по внешнему сигналу.
const frameGrabTimeout = 8 * time.Second

// Recent возвращает последние принятые сигналы.
func (s *TriggerService) Recent(ctx context.Context, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(ctx, `
		SELECT source, key, note, at, received_at, cameras
		FROM trigger_events ORDER BY received_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var source, key, note string
		var at, received time.Time
		var cameras int
		if err := rows.Scan(&source, &key, &note, &at, &received, &cameras); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"source": source, "key": key, "note": note,
			"at": at, "received_at": received, "cameras": cameras,
		})
	}
	return out, rows.Err()
}

// hasTriggerKey проверяет, разрешён ли ключ сигнала у источника.
func hasTriggerKey(items []string, v string) bool {
	for _, item := range items {
		if item == v {
			return true
		}
	}
	return false
}

// randomSecret — секрет источника. base64url без padding: его вставляют в
// конфиг чужой системы, и лишние символы там только мешают.
func randomSecret() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("nvr-%d", time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}
