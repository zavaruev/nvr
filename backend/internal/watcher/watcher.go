// Package watcher хранит задачи наблюдения и решает, какая из них совпала
// с новым событием детекции.
//
// Задача — это подписка, созданная человеком словами: «сообщи, когда
// увидишь номер 132». Разбор фразы живёт в другом слое; сюда критерии
// приходят уже разобранными, а сопоставление с событием здесь
// детерминированное и дешёвое. Языковую модель на каждом событии
// вызывать нельзя: это секунды и нестабильность на потоке кадров.
package watcher

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Типы срабатываний события. Совпадают с domain.TriggerType, но объявлены
// здесь, чтобы пакет не зависел от домена.
const (
	TriggerObject = "object"
	TriggerLine   = "line"
	TriggerPlate  = "plate"
	TriggerFace   = "face"
	TriggerACS    = "acs"
	TriggerAudio  = "audio"
)

// Режимы сравнения номеров.
//
// «132» в живой речи почти всегда фрагмент или код региона, а не полный
// номер. Поэтому по умолчанию — вхождение; точное сравнение нужно реже.
const (
	PlateContains = "contains"
	PlateExact    = "exact"
	PlateRegion   = "region"
)

// PlatePattern — правило сравнения распознанного номера.
type PlatePattern struct {
	Mode  string `json:"mode"`
	Value string `json:"value"`
}

// Intent — фраза, разобранная до подтверждения человеком.
//
// Промежуточная структура между разбором текста и записью задачи. Нужна,
// чтобы разбор не писал в базу: сначала человек видит, что поняла система,
// и только потом задача создаётся. Имя камеры и человека здесь ещё в том
// виде, как их назвал человек, — разрешение в идентификаторы делает тот,
// кто знает справочники.
type Intent struct {
	Person        string   `json:"person"`
	Plate         string   `json:"plate"`
	PlateMode     string   `json:"plate_mode"`
	ObjectClasses []string `json:"object_classes"`
	Colors        []string `json:"colors"`
	Camera        string   `json:"camera"`
	Once          bool     `json:"once"`
}

// Task — задача наблюдения.
type Task struct {
	ID         uuid.UUID  `json:"id"`
	Title      string     `json:"title"`
	SourceText string     `json:"source_text"`
	CreatedBy  *uuid.UUID `json:"created_by,omitempty"`
	// Channel и Target — адресат. У Telegram это chat_id, у push — user_id.
	// Без адресата задача бессмысленна: «сообщи мне» не должно уходить
	// всему объекту.
	Channel string `json:"channel"`
	Target  string `json:"target"`

	// Channels — куда доставлять: telegram, push, max. Пустой список
	// означает «как раньше» — единственный канал из Channel. Отдельный
	// список, а не набор задач: критерии у задачи одни, и три копии
	// разошлись бы при первой же правке.
	Channels []string `json:"channels"`

	// MessageText — свой текст уведомления с подстановками. Пусто —
	// собирается автоматически, как раньше.
	MessageText string `json:"message_text"`

	// NotifyFromMin / NotifyToMin — окно уведомлений в минутах от полуночи.
	// NULL с любой стороны — без ограничения с этой стороны. Окно может
	// переходить через полночь: 22:00 → 07:00.
	NotifyFromMin *int `json:"notify_from_min,omitempty"`
	NotifyToMin   *int `json:"notify_to_min,omitempty"`

	DetectionKinds []string       `json:"detection_kinds"`
	ObjectClasses  []string       `json:"object_classes"`
	Colors         []string       `json:"colors"`
	CameraIDs      []uuid.UUID    `json:"camera_ids"`
	MatchTypes     []string       `json:"match_types"`
	PersonNames    []string       `json:"person_names"`
	FaceIDs        []uuid.UUID    `json:"face_ids"`
	PlatePatterns  []PlatePattern `json:"plate_patterns"`

	Semantic  bool    `json:"semantic"`
	QueryText string  `json:"query_text"`
	MinScore  float32 `json:"min_score"`

	SendSnapshot bool `json:"send_snapshot"`
	SendClip     bool `json:"send_clip"`

	// SpeakText — фраза, которую камера произносит на динамике при
	// срабатывании. Пусто — не озвучивать.
	//
	// Подстановки: {camera}, {object}, {name}, {plate}, {time}.
	// Шаблон, а не готовый текст: одна задача может покрывать несколько
	// камер, и фраза «внимание, камера Кухня» должна называть ту, что
	// сработала, а не первую из списка.
	SpeakText  string `json:"speak_text"`
	SpeakVoice string `json:"speak_voice"`

	// SpeakCameraIDs — на каких камерах произносить фразу. Пустой
	// список означает «на той камере, где сработало событие»: это
	// прежнее поведение и самый частый случай.
	//
	// Отдельное поле, а не фильтр камер: камера события и камера с
	// динамиком — разные вещи. «Увидели на въезде — скажи в беседке».
	SpeakCameraIDs []uuid.UUID `json:"speak_camera_ids"`

	// CooldownMinutes — сколько минут не повторять уведомление по той же
	// личности на той же камере. 0 — без задержки.
	CooldownMinutes int  `json:"cooldown_minutes"`
	Once            bool `json:"once"`

	Active    bool       `json:"active"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`

	TriggeredCount  int        `json:"triggered_count"`
	LastTriggeredAt *time.Time `json:"last_triggered_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// Input — что приходит при создании задачи.
//
// Числовые и булевы поля — указатели: ноль и false должны отличаться от
// «не передали», иначе интерфейс не смог бы выключить умолчание.
type Input struct {
	Title          string         `json:"title"`
	SourceText     string         `json:"source_text"`
	Channel        string         `json:"channel"`
	Target         string         `json:"target"`
	DetectionKinds []string       `json:"detection_kinds"`
	ObjectClasses  []string       `json:"object_classes"`
	Colors         []string       `json:"colors"`
	CameraIDs      []uuid.UUID    `json:"camera_ids"`
	MatchTypes     []string       `json:"match_types"`
	PersonNames    []string       `json:"person_names"`
	FaceIDs        []uuid.UUID    `json:"face_ids"`
	PlatePatterns  []PlatePattern `json:"plate_patterns"`

	Semantic  *bool    `json:"semantic,omitempty"`
	QueryText string   `json:"query_text"`
	MinScore  *float32 `json:"min_score,omitempty"`

	SendSnapshot *bool      `json:"send_snapshot,omitempty"`
	SendClip     *bool      `json:"send_clip,omitempty"`
	Cooldown     *int       `json:"cooldown_minutes,omitempty"`
	Once         *bool      `json:"once,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`

	// Channels — несколько каналов сразу. Пустой список — берётся Channel.
	Channels []string `json:"channels,omitempty"`
	// MessageText — текст уведомления с подстановками; пусто — автотекст.
	MessageText string `json:"message_text"`
	// NotifyFromMin / NotifyToMin — окно уведомлений, минуты от полуночи.
	NotifyFromMin *int `json:"notify_from_min"`
	NotifyToMin   *int `json:"notify_to_min"`
	// SpeakCameraIDs — камеры с динамиком для озвучки.
	SpeakCameraIDs []uuid.UUID `json:"speak_camera_ids"`

	// SpeakText и SpeakVoice — озвучка на динамике камеры при
	// срабатывании (см. Task.SpeakText).
	SpeakText  string `json:"speak_text"`
	SpeakVoice string `json:"speak_voice"`
}

// Trigger — одно срабатывание события.
//
// Копия domain.EventTrigger сделана намеренно: пакет наблюдений не должен
// зависеть от домена и от пакета nats, иначе появится цикл импортов.
type Trigger struct {
	Type   string
	Detail string
}

// Features — то, что известно о событии для сравнения.
//
// Отдельная структура, а не DetectionEvent: здесь только нужные поля, и
// пакет остаётся независимым от транспорта.
type Features struct {
	EventID     uuid.UUID
	CameraID    uuid.UUID
	CameraName  string
	ObjectClass string
	Color       string
	// Kind — главный триггер события: object, line, plate, face, acs, audio.
	Kind          string
	TriggerType   string
	TriggerDetail string
	MatchedName   string
	MatchedID     uuid.UUID
	// MatchType — результат справочника: unknown, known, blocked.
	MatchType string
	// PlateText — сырой текст номера от OCR. В триггерах номер бывает
	// подписан («неизвестный: А123ВС»), а сравнивать нужно именно знак.
	PlateText string
	Triggers  []Trigger
	// Embedding — вектор кадра события для смысловых задач.
	Embedding      []float32
	EmbeddingModel string
	Time           time.Time
	Snapshot       []byte
}

// Hit — совпадение, готовое к доставке.
type Hit struct {
	Task       Task
	EventID    uuid.UUID
	CameraID   uuid.UUID
	CameraName string
	// EventType — тип события для текста: plate, face, object.
	EventType    string
	Detail       string
	MatchedName  string
	ObjectClass  string
	Time         time.Time
	Snapshot     []byte
	SendSnapshot bool // SuppressedCount — сколько совпадений по этой же задаче было подавлено
	// задержкой повторов с прошлого сообщения. Идёт в текст: человек должен
	// знать, что событий было больше, а не думать, что система ослепла.
	SuppressedCount int
}

// Deliverer отправляет уведомление адресату.
//
// Интерфейс, а не конкретный сервис уведомлений: пакет наблюдений не
// должен зависеть от Telegram и от порядка инициализации, а в тестах
// достаточно заглушки, записывающей доставки.
type Deliverer interface {
	DeliverWatch(ctx context.Context, hit Hit)
}

// matchesCriteria проверяет точные признаки задачи.
//
// Смысловой критерий проверяется отдельно, в сервисе: для него нужна
// модель и кэш вектора запроса.
func (t Task) matchesCriteria(f Features) bool {
	if len(t.CameraIDs) > 0 && !containsUUID(t.CameraIDs, f.CameraID) {
		return false
	}

	if len(t.DetectionKinds) > 0 {
		kinds := eventKinds(f)
		if !intersectsFold(t.DetectionKinds, kinds) {
			return false
		}
	}

	if len(t.ObjectClasses) > 0 && !containsFold(t.ObjectClasses, f.ObjectClass) {
		return false
	}

	if len(t.Colors) > 0 && !containsFold(t.Colors, f.Color) {
		return false
	}

	if len(t.MatchTypes) > 0 && !containsFold(t.MatchTypes, f.MatchType) {
		return false
	}

	if !personMatches(t, f) {
		return false
	}
	if !plateMatches(t, f) {
		return false
	}
	return true
}

// personMatches проверяет критерий «человек».
//
// Пустой список имён и идентификаторов означает «не ограничивать»: задача
// может быть про номер или про класс объекта.
func personMatches(t Task, f Features) bool {
	if len(t.PersonNames) == 0 && len(t.FaceIDs) == 0 {
		return true
	}

	if f.MatchedName != "" && containsFold(t.PersonNames, f.MatchedName) {
		return true
	}
	if f.MatchedID != uuid.Nil && containsUUID(t.FaceIDs, f.MatchedID) {
		return true
	}
	for _, tr := range f.Triggers {
		if tr.Type == string(TriggerFace) && containsFold(t.PersonNames, tr.Detail) {
			return true
		}
	}
	return false
}

// plateMatches проверяет критерий «номер».
//
// Пустой список правил означает «не ограничивать».
func plateMatches(t Task, f Features) bool {
	if len(t.PlatePatterns) == 0 {
		return true
	}
	for _, value := range plateValues(f) {
		for _, p := range t.PlatePatterns {
			if platePatternMatch(p, value) {
				return true
			}
		}
	}
	return false
}

// platePatternMatch сравнивает номер с правилом.
func platePatternMatch(p PlatePattern, plate string) bool {
	value := NormalizePlate(p.Value)
	if value == "" {
		return false
	}
	plate = NormalizePlate(plate)

	switch p.Mode {
	case PlateExact:
		return plate == value
	case PlateRegion:
		// Код региона — это хвост номера. «132» как регион не бывает, но
		// пользователь мог назвать последние цифры, и суффикс — самый
		// предсказуемый способ это трактовать.
		return strings.HasSuffix(plate, value)
	default: // PlateContains и неизвестный режим
		return strings.Contains(plate, value)
	}
}

// plateValues собирает все варианты номера из события.
func plateValues(f Features) []string {
	out := make([]string, 0, 3)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, existing := range out {
			if existing == v {
				return
			}
		}
		out = append(out, v)
	}

	add(f.PlateText)
	// В триггере номер подписан: «неизвестный: А123ВС», «заблокирован: ...».
	// Для сравнения нужен сам знак, поэтому подпись отрезаем.
	if f.TriggerType == string(TriggerPlate) {
		add(cleanTriggerDetail(f.TriggerDetail))
	}
	for _, tr := range f.Triggers {
		if tr.Type == string(TriggerPlate) {
			add(cleanTriggerDetail(tr.Detail))
		}
	}
	return out
}

// cleanTriggerDetail отрезает служебную подпись от значения.
func cleanTriggerDetail(s string) string {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{"неизвестный:", "неизвестное лицо", "заблокирован:"} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	return s
}

// eventKinds собирает все типы срабатываний события.
//
// Смотреть только на главный триггер нельзя: человек, лицо и номер
// приходят одним событием, и задача «сообщи о лице» не должна теряться
// из-за того, что главным оказался объект.
func eventKinds(f Features) []string {
	out := make([]string, 0, 4)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, existing := range out {
			if existing == v {
				return
			}
		}
		out = append(out, v)
	}
	add(f.Kind)
	add(f.TriggerType)
	for _, tr := range f.Triggers {
		add(tr.Type)
	}
	return out
}

// identity возвращает «личность» события для отсечения повторов.
//
// Имя или номер важнее класса: две разные машины подряд — это два разных
// сообщения, а серия кадров одной машины — одно.
func (t Task) identity(f Features) string {
	if f.MatchedName != "" {
		return strings.ToLower(f.MatchedName)
	}
	if plate := NormalizePlate(f.PlateText); plate != "" {
		return plate
	}
	for _, tr := range f.Triggers {
		detail := cleanTriggerDetail(tr.Detail)
		if detail != "" {
			return strings.ToLower(detail)
		}
	}
	return f.ObjectClass
}

// NormalizePlate приводит номер к виду для сравнения: только буквы и
// цифры, верхний регистр.
//
// Повторяет логику репозитория распознавания: OCR и человек вводят номера
// по-разному («А 123 ВС-77»), и сравнивать их можно только в этой форме.
func NormalizePlate(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		switch {
		case r >= 'А' && r <= 'Я', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func containsFold(items []string, value string) bool {
	if value == "" {
		return false
	}
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), strings.TrimSpace(value)) {
			return true
		}
	}
	return false
}

func intersectsFold(allowed, values []string) bool {
	for _, v := range values {
		if containsFold(allowed, v) {
			return true
		}
	}
	return false
}

func containsUUID(items []uuid.UUID, id uuid.UUID) bool {
	if id == uuid.Nil {
		return false
	}
	for _, item := range items {
		if item == id {
			return true
		}
	}
	return false
}
