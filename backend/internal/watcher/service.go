package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/vector"
	"github.com/rs/zerolog/log"
)

// ErrEmptyTask — задача без критериев.
//
// Такая подписка срабатывала бы на каждое событие парка, то есть
// превратилась бы в поток мусора. Лучше отказать на создании, чем
// объяснять оператору, почему телефон разрывается.
var ErrEmptyTask = errors.New("задача без критериев: укажите камеру, номер, человека или объект")

// TextEmbedder считает вектор текста запроса для смысловых задач.
//
// Интерфейс, а не клиент NATS: сервис не должен зависеть от транспорта,
// а в тестах достаточно заглушки.
type TextEmbedder interface {
	EmbedText(ctx context.Context, text string) ([]float32, string, float64, float64, error)
}

// cachedVector — вектор текста задачи, посчитанный один раз.
type cachedVector struct {
	vector []float32
	model  string
	at     time.Time
}

// Service хранит задачи наблюдения и сопоставляет их с событиями.
//
// Активные задачи держим в памяти и перечитываем раз в несколько секунд:
// событий бывает несколько в минуту, и обращаться к базе на каждое — лишняя
// работа. Ту же схему использует кэш сохранённых поисков.
type Service struct {
	db *pgxpool.Pool

	mu          sync.RWMutex
	cache       []Task
	loadedAt    time.Time
	reloadEvery time.Duration

	// embedder и queryVectors — смысловые задачи. Без модели задачи по
	// точным признакам работают как обычно, а смысловые просто не
	// срабатывают: присылать всё подряд было бы хуже, чем ничего.
	embedder     TextEmbedder
	queryVectors map[uuid.UUID]cachedVector

	// deliverer отправляет совпадения адресату. nil допустим: сервис
	// работает в режиме только-сопоставления (например, в тестах).
	deliverer Deliverer

	// speaker озвучивает фразу на динамике камеры, если задача это просит.
	// nil — озвучки нет, задачи без SpeakText работают как раньше.
	speaker Speaker

	// cooldowns — время последней доставки по ключу «задача|личность|камера».
	cooldownsMu sync.Mutex
	cooldowns   map[string]time.Time
	// suppressed — сколько совпадений подавлено окном повторов по задаче.
	// Считаем по задаче, а не по ключу: в сводке «ещё N событий» речь о
	// подписке целиком, а не об одной машине.
	suppressed map[uuid.UUID]int
}

// NewService создаёт сервис с пустым кэшем.
func NewService(db *pgxpool.Pool) *Service {
	return &Service{
		db:           db,
		reloadEvery:  15 * time.Second,
		queryVectors: make(map[uuid.UUID]cachedVector),
		cooldowns:    make(map[string]time.Time),
		suppressed:   make(map[uuid.UUID]int),
	}
}

// WithDeliverer подключает доставку уведомлений.
func (s *Service) WithDeliverer(d Deliverer) *Service {
	s.deliverer = d
	return s
}

// Speaker произносит фразу на динамике камеры.
//
// Функция, а не сервис: наблюдениям не нужно знать про синтез и
// обратный канал, а в тестах достаточно записать вызов.
type Speaker func(ctx context.Context, cameraID uuid.UUID, text, voice string)

// WithSpeaker подключает озвучку фраз при срабатывании задачи.
//
// Без него поле SpeakText всё равно сохраняется: установка без динамиков
// продолжает работать, а задача не обрастает ошибками.
func (s *Service) WithSpeaker(fn Speaker) *Service {
	s.speaker = fn
	return s
}

// WithEmbedder подключает модель «текст → вектор» для смысловых задач.
func (s *Service) WithEmbedder(e TextEmbedder) *Service {
	s.embedder = e
	return s
}

// List возвращает все задачи, включая выключенные: по ним строится
// страница управления, и человек должен видеть, что он когда-то завёл.
func (s *Service) List(ctx context.Context) ([]Task, error) {
	rows, err := s.db.Query(ctx, selectTasks+` ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Task, 0, 8)
	for rows.Next() {
		item, scanErr := scanTask(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListForOwner возвращает задачи, созданные этой учётной записью.
//
// Зачем отдельно от ListForTarget. Раньше задача адресовалась одним каналом,
// и выборка шла по channel+target. С появлением нескольких каналов задача из
// браузера может быть без канала push (только Telegram, только озвучка), и
// по старому фильтру она пропадала из списка — создать её было можно, а
// увидеть и отредактировать нельзя. Владелец записан в created_by при
// создании, поэтому он и есть правильный признак.
func (s *Service) ListForOwner(ctx context.Context, owner uuid.UUID) ([]Task, error) {
	rows, err := s.db.Query(ctx, selectTasks+`
		WHERE created_by = $1
		ORDER BY created_at DESC`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Task, 0, 8)
	for rows.Next() {
		item, scanErr := scanTask(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListForTarget возвращает задачи конкретного адресата.
//
// Нужен боту и приложению: человек должен видеть СВОИ задачи, а не весь
// список объекта. Фильтр идёт в запросе, а не в памяти: задач со временем
// может быть много.
func (s *Service) ListForTarget(ctx context.Context, channel, target string) ([]Task, error) {
	rows, err := s.db.Query(ctx, selectTasks+`
		WHERE channel = $1 AND target = $2
		ORDER BY created_at DESC`, channel, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Task, 0, 8)
	for rows.Next() {
		item, scanErr := scanTask(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Create добавляет задачу наблюдения.
func (s *Service) Create(ctx context.Context, input Input, createdBy uuid.UUID) (*Task, error) {
	normalizeInput(&input)

	if !hasCriteria(input) {
		return nil, ErrEmptyTask
	}
	// Адресат обязателен только для приложения: там получатель — конкретный
	// человек. Telegram и MAX берут чат из общих настроек уведомлений, и
	// задача, заведённая в браузере, своего адресата не имеет.
	if strings.TrimSpace(input.Target) == "" && onlyPush(normalizedChannels(input)) {
		return nil, errors.New("не указан адресат: задача должна знать, кому сообщать")
	}

	semantic := input.Semantic != nil && *input.Semantic
	if semantic && strings.TrimSpace(input.QueryText) == "" {
		return nil, errors.New("смысловая задача требует текста запроса")
	}

	sendSnapshot := true
	if input.SendSnapshot != nil {
		sendSnapshot = *input.SendSnapshot
	}
	// Клип включён по умолчанию: задача наблюдения нужна ради доказательства,
	// а снимок один не всегда отвечает на вопрос «что произошло». Если
	// запись по событию выключена, доставщик отправит только снимок.
	sendClip := true
	if input.SendClip != nil {
		sendClip = *input.SendClip
	}
	once := input.Once != nil && *input.Once
	cooldown := 10
	if input.Cooldown != nil {
		cooldown = *input.Cooldown
	}
	if cooldown < 0 {
		cooldown = 0
	}
	minScore := float32(0.2)
	if input.MinScore != nil && *input.MinScore > 0 && *input.MinScore <= 1 {
		minScore = *input.MinScore
	}

	patternsJSON, _ := json.Marshal(nonNilPatterns(input.PlatePatterns))

	row := s.db.QueryRow(ctx, `
		INSERT INTO watch_tasks
			(title, source_text, created_by, channel, target,
			 detection_kinds, object_classes, colors, camera_ids, match_types,
			 person_names, face_ids, plate_patterns, semantic, query_text, min_score,
			 send_snapshot, send_clip, speak_text, speak_voice,
			 cooldown_minutes, once, expires_at,
			 channels, message_text, notify_from_min, notify_to_min, speak_camera_ids)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28)
		RETURNING `+taskColumns,
		titleFor(input), strings.TrimSpace(input.SourceText), nullableUUID(createdBy),
		input.Channel, strings.TrimSpace(input.Target),
		emptyIfNil(input.DetectionKinds), emptyIfNil(input.ObjectClasses),
		emptyIfNil(input.Colors), emptyIfNil(input.CameraIDs),
		emptyIfNil(input.MatchTypes), emptyIfNil(input.PersonNames),
		emptyIfNil(input.FaceIDs), patternsJSON,
		semantic, strings.TrimSpace(input.QueryText), minScore,
		sendSnapshot, sendClip,
		strings.TrimSpace(input.SpeakText), strings.TrimSpace(input.SpeakVoice),
		cooldown, once, input.ExpiresAt,
		normalizedChannels(input), strings.TrimSpace(input.MessageText),
		clampMinutes(input.NotifyFromMin), clampMinutes(input.NotifyToMin),
		emptyIfNil(input.SpeakCameraIDs),
	)

	item, err := scanTask(row)
	if err != nil {
		return nil, err
	}
	s.invalidate()
	return &item, nil
}

// UpdateInput — изменение задачи.
//
// Здесь меняется всё, включая критерии. Раньше критерии не правились
// намеренно: задачу заводили словами, и «правка» критериев означала бы
// другую задачу. В браузере человек видит форму и правит в ней то, что сам
// же заполнил; запрет на правку критериев заставлял бы удалять и заводить
// задачу заново, теряя историю срабатываний.
//
// Указатели нужны, чтобы «не передали» отличалось от «передали пусто»:
// очистить список камер — такая же правка, как его заполнить.
type UpdateInput struct {
	Title    *string `json:"title,omitempty"`
	Active   *bool   `json:"active,omitempty"`
	Cooldown *int    `json:"cooldown_minutes,omitempty"`
	// SpeakText и SpeakVoice меняются отдельно от критериев: фразу
	// охранного оповещения часто правят после первых срабатываний,
	// когда слышно, как она звучит в живую.
	SpeakText  *string `json:"speak_text,omitempty"`
	SpeakVoice *string `json:"speak_voice,omitempty"`

	DetectionKinds *[]string `json:"detection_kinds,omitempty"`
	ObjectClasses  *[]string `json:"object_classes,omitempty"`
	Colors         *[]string `json:"colors,omitempty"`
	CameraIDs      *[]uuid.UUID `json:"camera_ids,omitempty"`
	MatchTypes     *[]string `json:"match_types,omitempty"`
	PersonNames    *[]string `json:"person_names,omitempty"`
	PlatePatterns  *[]PlatePattern `json:"plate_patterns,omitempty"`

	SendSnapshot *bool `json:"send_snapshot,omitempty"`
	SendClip     *bool `json:"send_clip,omitempty"`
	Once         *bool `json:"once,omitempty"`

	Channels    *[]string `json:"channels,omitempty"`
	MessageText *string   `json:"message_text,omitempty"`
	// NotifyFromMin / NotifyToMin: -1 означает «снять ограничение».
	NotifyFromMin *int `json:"notify_from_min,omitempty"`
	NotifyToMin   *int `json:"notify_to_min,omitempty"`
	// SpeakCameraIDs — камеры с динамиком; пустой список — камера события.
	SpeakCameraIDs *[]uuid.UUID `json:"speak_camera_ids,omitempty"`
}

// Update меняет задачу целиком или частично.
func (s *Service) Update(ctx context.Context, id uuid.UUID, in UpdateInput) error {
	if in.Title == nil && in.Active == nil && in.Cooldown == nil &&
		in.SpeakText == nil && in.SpeakVoice == nil &&
		in.DetectionKinds == nil && in.ObjectClasses == nil && in.Colors == nil &&
		in.CameraIDs == nil && in.MatchTypes == nil && in.PersonNames == nil &&
		in.PlatePatterns == nil && in.SendSnapshot == nil && in.SendClip == nil &&
		in.Once == nil && in.Channels == nil && in.MessageText == nil &&
		in.NotifyFromMin == nil && in.NotifyToMin == nil && in.SpeakCameraIDs == nil {
		return errors.New("нечего менять")
	}

	// Списки приходят указателями: nil — не менять, пустой список — очистить.
	// Поэтому для массивов не COALESCE, а явная развилка.
	var patternsJSON []byte
	if in.PlatePatterns != nil {
		patternsJSON, _ = json.Marshal(nonNilPatterns(*in.PlatePatterns))
	}

	_, err := s.db.Exec(ctx, `
		UPDATE watch_tasks SET
			title = COALESCE($2, title),
			active = COALESCE($3, active),
			cooldown_minutes = COALESCE($4, cooldown_minutes),
			speak_text = COALESCE($5, speak_text),
			speak_voice = COALESCE($6, speak_voice),
			detection_kinds = CASE WHEN $7::text[] IS NULL THEN detection_kinds ELSE $7 END,
			object_classes = CASE WHEN $8::text[] IS NULL THEN object_classes ELSE $8 END,
			colors = CASE WHEN $9::text[] IS NULL THEN colors ELSE $9 END,
			camera_ids = CASE WHEN $10::uuid[] IS NULL THEN camera_ids ELSE $10 END,
			match_types = CASE WHEN $11::text[] IS NULL THEN match_types ELSE $11 END,
			person_names = CASE WHEN $12::text[] IS NULL THEN person_names ELSE $12 END,
			plate_patterns = CASE WHEN $13::jsonb IS NULL THEN plate_patterns ELSE $13 END,
			send_snapshot = COALESCE($14, send_snapshot),
			send_clip = COALESCE($15, send_clip),
			once = COALESCE($16, once),
			channels = CASE WHEN $17::text[] IS NULL THEN channels ELSE $17 END,
			message_text = COALESCE($18, message_text),
			-- -1 значит «снять ограничение»: NULL в базе и есть «без окна»,
			-- а отличить «не передали» от «снять» можно только отдельным
			-- значением. Отрицательные числа иначе не имеют смысла.
			notify_from_min = CASE WHEN $19::int IS NULL THEN notify_from_min
				WHEN $19 < 0 THEN NULL ELSE $19 END,
			notify_to_min = CASE WHEN $20::int IS NULL THEN notify_to_min
				WHEN $20 < 0 THEN NULL ELSE $20 END,
			speak_camera_ids = CASE WHEN $21::uuid[] IS NULL THEN speak_camera_ids ELSE $21 END
		WHERE id = $1`,
		id, in.Title, in.Active, in.Cooldown, in.SpeakText, in.SpeakVoice,
		derefStrings(in.DetectionKinds), derefStrings(in.ObjectClasses),
		derefStrings(in.Colors), derefUUIDs(in.CameraIDs),
		derefStrings(in.MatchTypes), derefStrings(in.PersonNames),
		nullableJSON(patternsJSON),
		in.SendSnapshot, in.SendClip, in.Once,
		derefChannels(in.Channels),
		in.MessageText, in.NotifyFromMin, in.NotifyToMin,
		derefUUIDs(in.SpeakCameraIDs))
	if err == nil {
		s.invalidate()
	}
	return err
}

// Delete удаляет задачу.
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Exec(ctx, `DELETE FROM watch_tasks WHERE id = $1`, id)
	if err == nil {
		s.invalidate()
	}
	return err
}

// Observe сопоставляет событие с активными задачами и доставляет совпадения.
//
// Вызывается на каждое сохранённое событие. Проверки идут от дешёвых к
// дорогим: камера и тип, потом личность и номер, и только затем смысл
// (для него нужен косинус по вектору).
func (s *Service) Observe(ctx context.Context, f Features) {
	s.reload()

	s.mu.RLock()
	tasks := make([]Task, len(s.cache))
	copy(tasks, s.cache)
	s.mu.RUnlock()

	now := time.Now()
	for _, task := range tasks {
		if task.ExpiresAt != nil && !task.ExpiresAt.After(now) {
			continue
		}
		if !task.matchesCriteria(f) {
			continue
		}
		if !s.matchesSemantic(task, f) {
			continue
		}
		// Расписание проверяем после критериев, но до кулдауна: событие
		// вне окна не должно ни доставляться, ни занимать место в истории
		// как «сообщено». Иначе человек увидит срабатывание ночной задачи
		// днём и решит, что расписание не работает.
		if !withinNotifyWindow(task, now) {
			continue
		}

		key := cooldownKey(task, f)
		if !s.cooldownAllows(task, key, now) {
			// Событие есть, но о нём уже сообщили недавно. Считаем его,
			// чтобы в следующем сообщении сказать «ещё N», а не соврать,
			// что ничего не было.
			s.bumpSuppressed(task.ID)
			continue
		}

		hit := buildHit(task, f)
		hit.SuppressedCount = s.takeSuppressed(task.ID)
		// Историю пишем до доставки: доставка уходит в горутину и может не
		// дойти (Telegram недоступен, приложение закрыто), а сам факт
		// срабатывания должен остаться в журнале задачи.
		s.recordHit(ctx, hit)
		if s.deliverer != nil {
			// Доставка не должна задерживать обработку следующих событий:
			// поход в Telegram занимает секунды, а события идут очередью.
			go s.deliverer.DeliverWatch(context.Background(), hit)
		}
		// Озвучка идёт параллельно доставке: синтез занимает секунды, а
		// фраза нужна там, где стоит человек, — то есть сразу. Кулдаун
		// уже проверен, поэтому повторов не будет.
		// Озвучка — такой же канал доставки, как мессенджер: она звучит,
		// только если её выбрали в задаче. Раньше фраза произносилась всегда,
		// когда была задана, и человек, оставивший текст от прошлого раза,
		// получал голос на камере, где его не ждали.
		if s.speaker != nil && task.SpeakText != "" && wantsSpeak(task) {
			if text := speakTextFor(task.SpeakText, f); text != "" {
				for _, camID := range speakTargets(task, f.CameraID) {
					go s.speaker(context.Background(), camID, text, task.SpeakVoice)
				}
			}
		}
		s.markCooldown(key, now)
		s.MarkTriggered(ctx, task.ID, task.Once)

		log.Info().
			Str("task", task.ID.String()).
			Str("camera", f.CameraName).
			Str("event", f.ObjectClass).
			Str("detail", f.TriggerDetail).
			Msg("watch: событие совпало с задачей наблюдения")
	}
}

// MarkTriggered увеличивает счётчик и при once выключает задачу.
func (s *Service) MarkTriggered(ctx context.Context, id uuid.UUID, once bool) {
	if once {
		_, err := s.db.Exec(ctx, `
			UPDATE watch_tasks
			SET triggered_count = triggered_count + 1,
			    last_triggered_at = now(),
			    active = false
			WHERE id = $1`, id)
		if err != nil {
			log.Warn().Err(err).Str("task", id.String()).Msg("watch: не удалось выключить задачу")
			return
		}
		s.invalidate()
		return
	}

	_, err := s.db.Exec(ctx, `
		UPDATE watch_tasks
		SET triggered_count = triggered_count + 1, last_triggered_at = now()
		WHERE id = $1`, id)
	if err != nil {
		log.Warn().Err(err).Str("task", id.String()).Msg("watch: не удалось обновить счётчик")
	}
}

// --- смысловое сравнение ---

func (s *Service) matchesSemantic(task Task, f Features) bool {
	if !task.Semantic {
		return true
	}
	if len(f.Embedding) == 0 || s.embedder == nil {
		// Вектор не посчитан или модели нет — уведомление не шлём:
		// лучше пропустить, чем присылать всё подряд.
		return false
	}
	vec, model, ok := s.queryVector(task)
	if !ok {
		return false
	}
	if f.EmbeddingModel != "" && model != "" && f.EmbeddingModel != model {
		return false
	}
	return vector.Cosine(f.Embedding, vec) >= task.MinScore
}

func (s *Service) queryVector(task Task) ([]float32, string, bool) {
	if s.embedder == nil || strings.TrimSpace(task.QueryText) == "" {
		return nil, "", false
	}

	now := time.Now()
	s.mu.RLock()
	cached, ok := s.queryVectors[task.ID]
	s.mu.RUnlock()
	if ok && now.Sub(cached.at) < 6*time.Hour {
		return cached.vector, cached.model, true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vec, model, _, _, err := s.embedder.EmbedText(ctx, task.QueryText)
	if err != nil || len(vec) == 0 {
		log.Warn().Err(err).Str("task", task.ID.String()).
			Msg("watch: не удалось посчитать вектор запроса")
		return nil, "", false
	}

	s.mu.Lock()
	s.queryVectors[task.ID] = cachedVector{vector: vec, model: model, at: now}
	s.mu.Unlock()
	return vec, model, true
}

// --- антиповтор ---

func cooldownKey(task Task, f Features) string {
	return task.ID.String() + "|" + task.identity(f) + "|" + f.CameraID.String()
}

func (s *Service) cooldownAllows(task Task, key string, now time.Time) bool {
	// Ноль означает «сообщать каждый раз»: так задают задачу про конкретный
	// номер, который появится один раз, и ждут каждое появление.
	if task.CooldownMinutes <= 0 {
		return true
	}

	s.cooldownsMu.Lock()
	defer s.cooldownsMu.Unlock()
	last, ok := s.cooldowns[key]
	if !ok {
		return true
	}
	return now.Sub(last) >= time.Duration(task.CooldownMinutes)*time.Minute
}

func (s *Service) markCooldown(key string, now time.Time) {
	s.cooldownsMu.Lock()
	defer s.cooldownsMu.Unlock()
	s.cooldowns[key] = now
	// Раз в несколько тысяч записей чистим старые: иначе карта растёт
	// вместе с числом разных номеров за всё время работы.
	if len(s.cooldowns) > 5000 {
		for k, at := range s.cooldowns {
			if now.Sub(at) > 24*time.Hour {
				delete(s.cooldowns, k)
			}
		}
	}
}

// bumpSuppressed запоминает подавленное совпадение.
func (s *Service) bumpSuppressed(id uuid.UUID) {
	s.cooldownsMu.Lock()
	defer s.cooldownsMu.Unlock()
	if s.suppressed == nil {
		s.suppressed = make(map[uuid.UUID]int)
	}
	s.suppressed[id]++
}

// takeSuppressed отдаёт и сбрасывает счётчик подавленных совпадений.
func (s *Service) takeSuppressed(id uuid.UUID) int {
	s.cooldownsMu.Lock()
	defer s.cooldownsMu.Unlock()
	n := s.suppressed[id]
	delete(s.suppressed, id)
	return n
}

// --- кэш ---

func (s *Service) reload() {
	s.mu.RLock()
	fresh := time.Since(s.loadedAt) < s.reloadEvery
	s.mu.RUnlock()
	if fresh {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := s.db.Query(ctx, selectTasks+` WHERE active AND (expires_at IS NULL OR expires_at > now())`)
	if err != nil {
		log.Warn().Err(err).Msg("watch: не удалось перечитать задачи")
		return
	}
	defer rows.Close()

	items := make([]Task, 0, 8)
	for rows.Next() {
		item, scanErr := scanTask(rows)
		if scanErr != nil {
			log.Warn().Err(scanErr).Msg("watch: не удалось прочитать задачу")
			continue
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		log.Warn().Err(rows.Err()).Msg("watch: не удалось перечитать задачи")
		return
	}

	s.mu.Lock()
	s.cache = items
	s.loadedAt = time.Now()
	s.mu.Unlock()
}

func (s *Service) invalidate() {
	s.mu.Lock()
	s.loadedAt = time.Time{}
	// Векторы сброшенных задач тоже чистим: их id больше не встретятся.
	s.queryVectors = make(map[uuid.UUID]cachedVector)
	s.mu.Unlock()

	// Счётчики подавленных совпадений относятся к старым критериям: после
	// правки задачи «ещё N» могло бы относиться уже к другому вопросу.
	s.cooldownsMu.Lock()
	s.suppressed = make(map[uuid.UUID]int)
	s.cooldownsMu.Unlock()
}

// --- вспомогательное ---

const taskColumns = `id, title, source_text, created_by, channel, target,
	detection_kinds, object_classes, colors, camera_ids, match_types,
	person_names, face_ids, plate_patterns, semantic, query_text, min_score,
        send_snapshot, send_clip, speak_text, speak_voice,
        cooldown_minutes, once, active, expires_at,
	channels, message_text, notify_from_min, notify_to_min, speak_camera_ids,
	triggered_count, last_triggered_at, created_at`
const selectTasks = `SELECT ` + taskColumns + ` FROM watch_tasks`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(row rowScanner) (Task, error) {
	var item Task
	var patternsRaw []byte
	err := row.Scan(
		&item.ID, &item.Title, &item.SourceText, &item.CreatedBy, &item.Channel, &item.Target,
		&item.DetectionKinds, &item.ObjectClasses, &item.Colors, &item.CameraIDs,
		&item.MatchTypes, &item.PersonNames, &item.FaceIDs, &patternsRaw,
		&item.Semantic, &item.QueryText, &item.MinScore,
		&item.SendSnapshot, &item.SendClip, &item.SpeakText, &item.SpeakVoice,
		&item.CooldownMinutes, &item.Once,
		&item.Active, &item.ExpiresAt,
		&item.Channels, &item.MessageText, &item.NotifyFromMin, &item.NotifyToMin,
		&item.SpeakCameraIDs,
		&item.TriggeredCount, &item.LastTriggeredAt, &item.CreatedAt,
	)
	if err != nil {
		return Task{}, err
	}
	if len(patternsRaw) > 0 {
		if err := json.Unmarshal(patternsRaw, &item.PlatePatterns); err != nil {
			return Task{}, fmt.Errorf("watch: разбор plate_patterns: %w", err)
		}
	}
	if item.PlatePatterns == nil {
		item.PlatePatterns = []PlatePattern{}
	}
	if item.DetectionKinds == nil {
		item.DetectionKinds = []string{}
	}
	if item.ObjectClasses == nil {
		item.ObjectClasses = []string{}
	}
	if item.Colors == nil {
		item.Colors = []string{}
	}
	if item.CameraIDs == nil {
		item.CameraIDs = []uuid.UUID{}
	}
	if item.MatchTypes == nil {
		item.MatchTypes = []string{}
	}
	if item.PersonNames == nil {
		item.PersonNames = []string{}
	}
	if item.FaceIDs == nil {
		item.FaceIDs = []uuid.UUID{}
	}
	if item.Channels == nil {
		item.Channels = []string{}
	}
	return item, nil
}

func buildHit(task Task, f Features) Hit {
	eventType := f.TriggerType
	if eventType == "" {
		eventType = f.Kind
	}
	detail := f.TriggerDetail
	if detail == "" {
		detail = f.MatchedName
	}
	if detail == "" {
		detail = f.ObjectClass
	}
	// Подстановки в свой текст уведомления делаем здесь, а не в доставщике:
	// у доставщика нет полей события, а шаблон один и тот же у озвучки и у
	// сообщения — так обе фразы не разойдутся в наборе подстановок.
	if strings.TrimSpace(task.MessageText) != "" {
		task.MessageText = speakTextFor(task.MessageText, f)
	}
	return Hit{
		Task:         task,
		EventID:      f.EventID,
		CameraID:     f.CameraID,
		CameraName:   f.CameraName,
		EventType:    eventType,
		Detail:       detail,
		MatchedName:  f.MatchedName,
		ObjectClass:  f.ObjectClass,
		Time:         f.Time,
		Snapshot:     f.Snapshot,
		SendSnapshot: task.SendSnapshot,
	}
}

func normalizeInput(in *Input) {
	in.Channel = strings.ToLower(strings.TrimSpace(in.Channel))
	if in.Channel == "" {
		// Старое поле повторяет первый канал: по нему доставляют задачи,
		// созданные до списка каналов, и пустое значение там означало бы
		// «неизвестно куда».
		for _, ch := range in.Channels {
			ch = strings.ToLower(strings.TrimSpace(ch))
			if knownChannel(ch) {
				in.Channel = ch
				break
			}
		}
		if in.Channel == "" {
			in.Channel = "telegram"
		}
	}
	if in.Title == "" {
		in.Title = strings.TrimSpace(in.SourceText)
	}
}

func titleFor(in Input) string {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = strings.TrimSpace(in.SourceText)
	}
	if title == "" {
		title = "Задача наблюдения"
	}
	return title
}

func hasCriteria(in Input) bool {
	return len(in.DetectionKinds) > 0 || len(in.ObjectClasses) > 0 ||
		len(in.Colors) > 0 || len(in.CameraIDs) > 0 || len(in.MatchTypes) > 0 ||
		len(in.PersonNames) > 0 || len(in.FaceIDs) > 0 || len(in.PlatePatterns) > 0 ||
		(in.Semantic != nil && *in.Semantic && strings.TrimSpace(in.QueryText) != "")
}

func nonNilPatterns(items []PlatePattern) []PlatePattern {
	if items == nil {
		return []PlatePattern{}
	}
	return items
}

func emptyIfNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func nullableUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// normalizedChannels — список каналов доставки при создании задачи.
//
// Пустой список означает «как раньше»: единственный канал из Channel.
// Неизвестные каналы отбрасываем здесь, а не при отправке: задача с
// опечаткой в канале иначе тихо не доставляла бы ничего, и человек искал
// бы причину в событиях.
func normalizedChannels(in Input) []string {
	out := make([]string, 0, len(in.Channels)+1)
	seen := map[string]bool{}
	for _, ch := range in.Channels {
		ch = strings.ToLower(strings.TrimSpace(ch))
		if !knownChannel(ch) || seen[ch] {
			continue
		}
		seen[ch] = true
		out = append(out, ch)
	}
	if len(out) == 0 && knownChannel(strings.ToLower(strings.TrimSpace(in.Channel))) {
		out = append(out, strings.ToLower(strings.TrimSpace(in.Channel)))
	}
	return out
}

// knownChannel — канал, который умеет доставлять задачи наблюдения.
func knownChannel(ch string) bool {
	switch ch {
	case "telegram", "push", "max", "tts":
		return true
	}
	return false
}

// onlyPush — задача адресована только в приложение.
func onlyPush(channels []string) bool {
	if len(channels) == 0 {
		return false
	}
	for _, ch := range channels {
		if ch != "push" {
			return false
		}
	}
	return true
}

// wantsSpeak — выбран ли канал озвучки.
//
// Задачи, заведённые до появления каналов, получают tts миграцией, поэтому
// здесь достаточно проверки списка: отдельной ветки «старый формат» нет.
func wantsSpeak(task Task) bool {
	for _, ch := range ChannelsFor(task) {
		if ch == "tts" {
			return true
		}
	}
	return false
}

// speakTargets — камеры, которые должны произнести фразу.
//
// Пустой список означает «камера события»: это прежнее поведение и самый
// частый случай — динамик на той же камере, что и смотрит.
//
// Камеры без повторов: две одинаковые строки в списке означали бы, что
// фраза начнёт звучать дважды с интервалом в доли секунды.
func speakTargets(task Task, eventCamera uuid.UUID) []uuid.UUID {
	if len(task.SpeakCameraIDs) == 0 {
		if eventCamera == uuid.Nil {
			return nil
		}
		return []uuid.UUID{eventCamera}
	}
	out := make([]uuid.UUID, 0, len(task.SpeakCameraIDs))
	seen := map[uuid.UUID]bool{}
	for _, id := range task.SpeakCameraIDs {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// clampMinutes приводит время окна к суткам. NULL остаётся NULL: это
// «без ограничения», а не «полночь».
func clampMinutes(v *int) *int {
	if v == nil {
		return nil
	}
	m := *v
	if m < 0 {
		return nil
	}
	if m > 24*60-1 {
		m = 24*60 - 1
	}
	return &m
}

// ChannelsFor возвращает каналы доставки задачи с учётом старого поля.
//
// Задачи из бота и приложения заводятся с одним каналом; список channels у
// них пуст. Дублировать логику выбора в доставщике нельзя: иначе задача,
// созданная до обновления, перестала бы приходить.
func ChannelsFor(task Task) []string {
	if len(task.Channels) > 0 {
		return task.Channels
	}
	if ch := strings.ToLower(strings.TrimSpace(task.Channel)); knownChannel(ch) {
		return []string{ch}
	}
	return nil
}

// withinNotifyWindow проверяет, попадает ли время в окно уведомлений.
//
// Окно может переходить через полночь (22:00 → 07:00): тогда «с» больше
// «до», и попадание считается по обе стороны. Пустые границы означают
// «без ограничения»: задача на весь день — обычный случай, и требовать
// вводить 00:00 и 23:59 не нужно.
func withinNotifyWindow(task Task, now time.Time) bool {
	from, to := task.NotifyFromMin, task.NotifyToMin
	if from == nil && to == nil {
		return true
	}
	minute := now.Hour()*60 + now.Minute()
	if from == nil {
		return minute < *to
	}
	if to == nil {
		return minute >= *from
	}
	if *from == *to {
		// Одинаковые границы означают «круглые сутки»: иначе окно было бы
		// пустым, и задача не сработала бы никогда.
		return true
	}
	if *from < *to {
		return minute >= *from && minute < *to
	}
	return minute >= *from || minute < *to
}

// derefStrings разворачивает указатель на список: nil остаётся nil, чтобы
// SQL отличил «не менять» от «очистить».
func derefStrings(v *[]string) []string {
	if v == nil {
		return nil
	}
	return emptyIfNil(*v)
}

func derefUUIDs(v *[]uuid.UUID) []uuid.UUID {
	if v == nil {
		return nil
	}
	if *v == nil {
		return []uuid.UUID{}
	}
	return *v
}

// derefChannels нормализует список каналов при правке.
func derefChannels(v *[]string) []string {
	if v == nil {
		return nil
	}
	out := make([]string, 0, len(*v))
	seen := map[string]bool{}
	for _, ch := range *v {
		ch = strings.ToLower(strings.TrimSpace(ch))
		if !knownChannel(ch) || seen[ch] {
			continue
		}
		seen[ch] = true
		out = append(out, ch)
	}
	return out
}

// nullableJSON отдаёт nil, если правил нет: jsonb-колонка хранит список, и
// пустая строка вместо NULL сломала бы разбор при чтении.
func nullableJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// speakTextFor собирает фразу из шаблона и полей события.
//
// Подстановка своя, а не общая из пакета озвучки: наблюдения не должны
// тянуть зависимость на сервис звука ради пяти строк замены.
func speakTextFor(tpl string, f Features) string {
	vars := map[string]string{
		"{camera}": f.CameraName,
		"{object}": objectWord(f.ObjectClass),
		// Имя и номер — только когда они правда известны: фраза
		// «внимание, прошёл неизвестный» на улице звучит странно.
		"{name}":   f.MatchedName,
		"{plate}":  f.PlateText,
		"{detail}": f.TriggerDetail,
		"{time}":   f.Time.Format("15:04"),
	}
	out := tpl
	for k, v := range vars {
		if v == "" {
			continue
		}
		out = strings.ReplaceAll(out, k, v)
	}
	// Незаменённые подстановки убираем: «камера » с висящим словом
	// человек на улице воспринимает как обрыв связи.
	for k := range vars {
		out = strings.ReplaceAll(out, k, "")
	}
	return strings.Join(strings.Fields(out), " ")
}

// objectWord переводит класс объекта в слово для речи.
// «person» в озвучке звучит как код, а не как предупреждение.
func objectWord(class string) string {
	switch class {
	case "person":
		return "человек"
	case "car", "vehicle", "truck", "bus":
		return "автомобиль"
	case "dog", "cat":
		return "животное"
	default:
		return ""
	}
}
