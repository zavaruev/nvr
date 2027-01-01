package domain

import (
	"time"

	"github.com/google/uuid"
)

// Охрана: зоны, режимы и текущее состояние.
//
// Почему код режима, а не только id. Режимы бывают системные (disarmed,
// perimeter, full) и пользовательские. Системные проверяются в подсистемах
// по коду — так код не зависит от того, какие строки оказались в базе, а
// переименование режима в интерфейсе не ломает проверки.

// Системные коды режимов.
const (
	// SecurityModeDisarmed — охрана выключена.
	SecurityModeDisarmed = "disarmed"
	// SecurityModePerimeter — охраняются только зоны с признаком perimeter.
	SecurityModePerimeter = "perimeter"
	// SecurityModeFull — охраняются все зоны режима.
	SecurityModeFull = "full"
)

// Уровни реакции режима.
const (
	// SecurityLevelSilent — событие пишется в архив, уведомлений нет.
	SecurityLevelSilent = "silent"
	// SecurityLevelNotify — плюс уведомления (push, Telegram, MQTT).
	SecurityLevelNotify = "notify"
	// SecurityLevelAlarm — плюс озвучка и требование подтверждения.
	SecurityLevelAlarm = "alarm"
)

// SecurityZone — именованный набор камер и дверей СКУД.
type SecurityZone struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	// Perimeter — зона считается периметром: в режиме perimeter охраняются
	// только такие зоны.
	Perimeter   bool        `json:"perimeter"`
	Description string      `json:"description"`
	CameraIDs   []uuid.UUID `json:"camera_ids"`
	// ControllerIDs — двери СКУД, входящие в зону.
	ControllerIDs []uuid.UUID `json:"controller_ids"`
	Active        bool        `json:"active"`
	CreatedAt     time.Time   `json:"created_at"`
}

// SecurityMode — режим охраны.
type SecurityMode struct {
	ID      uuid.UUID   `json:"id"`
	Code    string      `json:"code"`
	Name    string      `json:"name"`
	ZoneIDs []uuid.UUID `json:"zone_ids"`
	// Sources — какие источники событий относятся к этому режиму:
	// detection, acs, external.
	Sources []string `json:"sources"`
	Level   string   `json:"level"`
	// System — режим встроен: его нельзя удалить и нельзя поменять код.
	System    bool      `json:"system"`
	CreatedAt time.Time `json:"created_at"`
}

// SecurityState — текущее состояние охраны.
type SecurityState struct {
	ModeCode  string    `json:"mode_code"`
	ChangedAt time.Time `json:"changed_at"`
	// ChangedBy — кто переключил: user:<id>, schedule, mqtt, ha.
	ChangedBy string `json:"changed_by"`
	Reason    string `json:"reason"`
}

// SecurityModeLog — запись журнала переключений.
type SecurityModeLog struct {
	ID        int64  `json:"id"`
	ModeCode  string `json:"mode_code"`
	Previous  string `json:"previous"`
	ChangedBy string `json:"changed_by"`
	// ChangedByName — имя того, кто переключил.
	//
	// В базе хранится «user:<uuid>»: идентификатор переживает переименование
	// учётной записи. Но читать журнал приходит человек, и «user:91ffdea6…»
	// ему ничего не говорит. Имя подставляется при чтении.
	ChangedByName string    `json:"changed_by_name,omitempty"`
	Reason        string    `json:"reason"`
	ChangedAt     time.Time `json:"changed_at"`
}

// SecurityOverview — всё, что нужно странице «Охрана».
type SecurityOverview struct {
	State SecurityState  `json:"state"`
	Modes []SecurityMode `json:"modes"`
	// Zones — только активные: выключенная зона не участвует в охране,
	// но остаётся в базе, чтобы её можно было вернуть.
	Zones []SecurityZone `json:"zones"`
	// ArmedCameraIDs — камеры, которые сейчас под охраной. Готовый список,
	// чтобы интерфейс не повторял ту же логику, что и сервер.
	ArmedCameraIDs []uuid.UUID `json:"armed_camera_ids"`
}

// SecurityZoneRequest — создание и правка зоны.
type SecurityZoneRequest struct {
	Name          string      `json:"name"`
	Perimeter     *bool       `json:"perimeter,omitempty"`
	Description   string      `json:"description"`
	CameraIDs     []uuid.UUID `json:"camera_ids"`
	ControllerIDs []uuid.UUID `json:"controller_ids"`
	Active        *bool       `json:"active,omitempty"`
}

// SecurityModeRequest — создание и правка пользовательского режима.
//
// Code не принимается: он генерируется на сервере из названия и не меняется —
// на него могут ссылаться правила и автоматизации.
type SecurityModeRequest struct {
	Name    string      `json:"name"`
	ZoneIDs []uuid.UUID `json:"zone_ids"`
	Sources []string    `json:"sources"`
	Level   string      `json:"level"`
}

// SecuritySwitchRequest — переключение режима.
type SecuritySwitchRequest struct {
	// Mode — код режима (disarmed, perimeter, full или код пресета).
	Mode   string `json:"mode"`
	Reason string `json:"reason"`
}

// SecurityRule — правило: при событии в зоне и активном режиме выполнить
// действия.
//
// Правило — пара «условие → действия». Их у зоны может быть несколько:
// ночью нужен человек с озвучкой, днём — только запись, а открытие ворот
// пишет другую камеру.
type SecurityRule struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	// ModeCodes — режимы, в которых правило работает. Пусто — все, кроме
	// «снято с охраны»: снятая охрана означает «не реагировать».
	ModeCodes []string `json:"mode_codes"`
	// ZoneIDs — зоны правила. Пусто — любая.
	ZoneIDs []uuid.UUID `json:"zone_ids"`
	// Source — detection, acs или external.
	Source string `json:"source"`
	// ObjectClasses — классы объектов. Пусто — любые.
	ObjectClasses []string `json:"object_classes"`
	// MatchTypes — результат справочника: unknown, known, blocked.
	MatchTypes []string `json:"match_types"`
	// PlatePatterns — условие по распознанному номеру: точные номера или
	// шаблоны со «*» (А123ВС77, А123*, *147). Пусто — условие по номеру не
	// задано, правило срабатывает как раньше. Условие проверяется по
	// тексту номера события (пластина или номер из справочника).
	PlatePatterns []string `json:"plate_patterns"`
	// PlateCooldownSec — пауза по номеру: один проезд даёт несколько
	// чтений, и открывать ворота на каждое чтение нельзя. Ноль — пауза
	// только общая (CooldownSec) на камеру.
	PlateCooldownSec int `json:"plate_cooldown_sec"`
	// SpeechPatterns — условие по словам: стоп-слово или фраза, которую
	// надо услышать («караул», «открой калитку»). Сравнение по словам и
	// без учёта регистра, «*» внутри слова — любая его часть. Пусто —
	// условия по словам нет (сценарий по речи сработает на любую фразу).
	SpeechPatterns []string `json:"speech_patterns"`
	// RequireFaceSec — «и владельца в кадре»: сколько секунд назад на этой
	// же камере должно быть распознано известное лицо (то же, что у
	// владельца голоса, если он известен). Ноль — лицо не проверяется.
	// Нужно для голосовых команд на дверь: голос можно записать, и одному
	// голосу открытие двери доверять нельзя.
	RequireFaceSec int `json:"require_face_sec"`
	// AnyMode — выполнять правило в любом режиме охраны, включая «снято
	// с охраны»: открытие ворот по своему номеру — сценарий, а не реакция
	// на тревогу, и работает независимо от того, стоит ли объект на охране.
	AnyMode bool `json:"any_mode"`
	// CameraIDs — камеры сценария. Пусто — с любой камеры: сценарий «белая
	// машина с номером *217» часто относится только к въезду, и события с
	// других камер его трогать не должны.
	CameraIDs []uuid.UUID `json:"camera_ids"`
	// Colors — цвет объекта из детекции (white, black, grey, silver, …).
	// Пусто — любой цвет. Сравнение без учёта регистра; у машины смотрится
	// и общий color, и vehicle_color — они приходят от разных движков.
	Colors []string `json:"colors"`
	// Directions — направления пересечения линии камеры: forward, backward.
	// Пусто — направление не важно. Сама линия и её направление задаются в
	// настройках детекции камеры; здесь только отбор событий по тому, в
	// какую сторону объект пересёк линию. Направление нужно для сценариев
	// «заехал во двор» и «выехал со двора» на одной камере.
	Directions []string `json:"directions"`
	// MinSpeedKMH и MaxSpeedKMH — условие по измеренной скорости машины,
	// км/ч. Ноль — граница не задана. Событие без замера скорости условие
	// не выполняет: «быстрее 60» требует числа, а не догадки, а «медленнее
	// 10» не должно срабатывать на каждого пешехода.
	//
	// Направление для замеров скорости берётся из рубежей: от линии A к
	// линии B — forward, обратно — backward.
	MinSpeedKMH float64 `json:"min_speed_kmh"`
	MaxSpeedKMH float64 `json:"max_speed_kmh"`
	// UserIDs — пользователи сервера, к которым привязан распознанный номер
	// в справочнике номеров или лицо в справочнике лиц. Пусто — любой.
	// Условие отвечает на «приехал пользователь Катя» / «пришла Катя»,
	// не требуя перечислять её номера шаблонами: связь ведётся в справочниках.
	UserIDs []uuid.UUID `json:"user_ids"`
	// FaceIDs — конкретные лица из справочника лиц, по которым работает
	// сценарий. Пусто — не важно. Сравниваются идентификаторы, а не имена:
	// лицо могут переименовать или объединить дубль, а сценарий не должен
	// из-за этого перестать срабатывать. Условие работает только для
	// опознанных событий: нераспознанное лицо ни к какой записи не привязано.
	FaceIDs []uuid.UUID `json:"face_ids"`
	// MinSimilarity — минимальная похожесть совпадения со справочником
	// (0..1); ноль — условие не задано. Нужно там, где по одному факту
	// совпадения решение принимать нельзя: 30.12.2026 «himik лицо» открыл
	// калитку по чужому человеку с похожестью 0.40 при общем пороге 0.3.
	// У события без опознанной записи (unknown) условие не выполнено.
	MinSimilarity float64 `json:"min_similarity"`
	// MinConfidence — минимальная уверенность детекции события (0..1);
	// ноль — не проверять. У лица это оценка детектора лиц (та самая,
	// что лежит в confidence события), у объекта — детектора объектов.
	MinConfidence float64 `json:"min_confidence"`
	// Weekdays — дни недели, в которые сценарий работает; 0 = воскресенье …
	// 6 = суббота. Пусто — все дни.
	Weekdays []int `json:"weekdays"`
	// TimeFrom / TimeTo — окно суток «HH:MM» (местное время сервера). Пусто —
	// круглосуточно. Окно через полночь (22:00 → 06:00) — штатный случай.
	TimeFrom string          `json:"time_from"`
	TimeTo   string          `json:"time_to"`
	Actions  SecurityActions `json:"actions"`
	// CooldownSec — пауза по правилу на камеру.
	CooldownSec int       `json:"cooldown_sec"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
	// TriggeredCount — сколько раз сценарий сработал. Считает движок
	// правил в базе, а не интерфейс: страница «Сценарии» открывается
	// редко и должна показывать число, пережившее перезапуск сервера.
	TriggeredCount int `json:"triggered_count"`
	// LastTriggeredAt — время последнего срабатывания. nil — сценарий
	// ещё не срабатывал: это отличие важно показывать словами, а не
	// пустой строкой.
	LastTriggeredAt *time.Time `json:"last_triggered_at,omitempty"`
	// LastTriggerDetail — камера и что распознали при последнем
	// срабатывании. Пусто у правил, сработавших до появления счётчика.
	LastTriggerDetail string `json:"last_trigger_detail,omitempty"`
}

// SecurityRuleHit — одна сработка сценария: когда, по какому кадру и что
// сценарий сделал.
//
// Событие хранится ссылкой, а не копией: снимок, класс и подпись уже есть
// в журнале событий, и дублировать их значит платить за историю втрое.
// EventID пуст у события СКУД — снимка там нет.
type SecurityRuleHit struct {
	ID          int64     `json:"id"`
	RuleID      uuid.UUID `json:"rule_id"`
	RuleName    string    `json:"rule_name"`
	At          time.Time `json:"at"`
	CameraID    uuid.UUID `json:"camera_id,omitempty"`
	CameraName  string    `json:"camera_name"`
	EventID     string    `json:"event_id,omitempty"`
	ObjectClass string    `json:"object_class,omitempty"`
	MatchedID   uuid.UUID `json:"matched_id,omitempty"`
	MatchedName string    `json:"matched_name,omitempty"`
	PlateText   string    `json:"plate_text,omitempty"`
	// Similarity — похожесть совпадения со справочником (0 — совпадения не
	// было либо источник его не считает: у СКУД и у внешних сигналов).
	Similarity float64 `json:"similarity"`
	// Confidence — уверенность детекции события (0 у СКУД и внешних).
	Confidence float64 `json:"confidence"`
	// Detail — краткая подробность срабатывания («домофон · himik»).
	Detail string `json:"detail"`
	// Actions — что выполнил сценарий: ключ — действие (speak, open_door,
	// notify, record, ptz, http, home_assistant), значение — подробность
	// (текст фразы, дверь, канал). Пустая карта — действий не было.
	Actions map[string]string `json:"actions"`
	// SnapshotURL — ссылка на снимок события; пусто, если события нет.
	SnapshotURL string    `json:"snapshot_url,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// SecurityRuleReject — пропущенное событие сценария: событие подходило
// правилу по всем условиям, но не прошло числовой порог уверенности или
// похожести либо попало в паузу.
//
// Живёт только в памяти движка (не в базе): вопрос «почему лицо распознали,
// а сценарий не сработал» задают сразу после события, и хранить ради него
// поток чужих событий в базе незачем. Detail — готовая строка с числами:
// «похожесть 0.45 ниже порога 0.50».
type SecurityRuleReject struct {
	RuleID      uuid.UUID `json:"rule_id"`
	RuleName    string    `json:"rule_name"`
	At          time.Time `json:"at"`
	CameraID    uuid.UUID `json:"camera_id,omitempty"`
	CameraName  string    `json:"camera_name,omitempty"`
	EventID     uuid.UUID `json:"event_id,omitempty"`
	ObjectClass string    `json:"object_class,omitempty"`
	MatchedID   uuid.UUID `json:"matched_id,omitempty"`
	MatchedName string    `json:"matched_name,omitempty"`
	PlateText   string    `json:"plate_text,omitempty"`
	Similarity  float64   `json:"similarity"`
	Confidence  float64   `json:"confidence"`
	Detail      string    `json:"detail"`
}

// SecurityActions — что сделать при срабатывании.
//
// Указатели, а не значения: пустое действие должно отличаться от
// «выполнить с нулевыми полями». Лишнее действие в правиле — это лишняя
// озвучка ночью.
type SecurityActions struct {
	Record  *SecurityRecordAction  `json:"record,omitempty"`
	Speak   *SecuritySpeakAction   `json:"speak,omitempty"`
	Notify  *SecurityNotifyAction  `json:"notify,omitempty"`
	PTZ     *SecurityPTZAction     `json:"ptz,omitempty"`
	Webhook *SecurityWebhookAction `json:"webhook,omitempty"`
	// OpenDoor — открыть дверь СКУД. Работает и по номеру: свой номер
	// подъехал к воротам — ворота открываются без участия оператора.
	OpenDoor *SecurityOpenDoorAction `json:"open_door,omitempty"`
	// HTTP — исходящий HTTP-запрос: так сценарий вызывает сервис Home
	// Assistant, вебхук другого сервера или самодельную автоматизацию.
	HTTP *SecurityHTTPAction `json:"http,omitempty"`
	// HomeAssistant — действие в Home Assistant для сущности из списка:
	// включить реле ворот, нажать кнопку, открыть ворота. Адрес и токен
	// берутся из настроек сервера, в правиле хранится только сущность.
	HomeAssistant *SecurityHomeAssistantAction `json:"home_assistant,omitempty"`
}

// SecurityHomeAssistantAction — вызов действия Home Assistant для сущности.
type SecurityHomeAssistantAction struct {
	// EntityID — сущность Home Assistant: switch.door_open_4, cover.vorota.
	EntityID string `json:"entity_id"`
	// Action — что сделать: turn_on | turn_off | toggle (реле, свет),
	// open | close | stop (ворота), press (кнопка), run (сценарий).
	Action string `json:"action,omitempty"`
}

// SecurityOpenDoorAction — открыть дверь контроллера СКУД.
type SecurityOpenDoorAction struct {
	// ControllerID — контроллер, дверь которого открывается.
	ControllerID uuid.UUID `json:"controller_id"`
	// DoorID — номер двери на контроллере (у Z5R, Beward и др. свой).
	DoorID string `json:"door_id"`
}

// SecurityHTTPAction — исходящий HTTP-запрос по срабатыванию правила.
//
// Подстановки в URL, заголовках и теле: {plate} — распознанный номер,
// {camera} — имя камеры, {name} — имя из справочника, {detail} — подробность
// срабатывания, {time} — время события (ЧЧ:ММ), {time_iso} — полное время
// ISO 8601. Такой запрос прямо вызывает сервис Home Assistant:
//
//	POST http://homeassistant.local:8123/api/services/switch/turn_on
//	{"entity_id": "switch.gate"}
type SecurityHTTPAction struct {
	// URL — адрес запроса, http или https.
	URL string `json:"url"`
	// Method — GET, POST, PUT; по умолчанию POST (почти все вебхуки ждут
	// тело, а у GET с телом проблемы).
	Method string `json:"method,omitempty"`
	// Headers — дополнительные заголовки (например, Authorization для HA).
	Headers map[string]string `json:"headers,omitempty"`
	// Body — тело запроса (для POST/PUT).
	Body string `json:"body,omitempty"`
	// TimeoutSec — сколько ждать ответа. По умолчанию 5 секунд: событие
	// охраны не должно висеть из-за недоступного внешнего сервера.
	TimeoutSec int `json:"timeout_sec,omitempty"`
}

// SecurityRecordAction — запись клипа.
type SecurityRecordAction struct {
	// Mode: "cameras" — писать перечисленные камеры; "zone" — все камеры
	// зоны, в которой случилось событие. Пусто — камера события.
	Mode      string      `json:"mode,omitempty"`
	CameraIDs []uuid.UUID `json:"camera_ids,omitempty"`
	PreSec    int         `json:"pre_sec"`
	PostSec   int         `json:"post_sec"`
}

// SecuritySpeakAction — фраза на динамиках камер.
type SecuritySpeakAction struct {
	// Text с подстановками {camera}, {object}, {time}.
	Text  string `json:"text"`
	Voice string `json:"voice,omitempty"`
	// CameraIDs — на каких камерах говорить. Пусто — камера события.
	//
	// Несколько камер нужны там, где динамик стоит не на каждой: у ворот
	// и на въезде предупреждение должно звучать одновременно, а событие
	// приходит с одной камеры.
	CameraIDs []uuid.UUID `json:"camera_ids,omitempty"`
	// Repeat — сколько раз повторить фразу (1–5). Человек у калитки
	// не всегда слышит первую фразу: она звучит, когда он ещё идёт.
	Repeat int `json:"repeat,omitempty"`
	// DelaySec — пауза перед первой фразой. Нужна, когда динамик должен
	// заговорить не сразу: например, через пять секунд после открытия
	// ворот, когда машина уже въехала.
	DelaySec int `json:"delay_sec,omitempty"`
}

// SecurityNotifyAction — уведомление (push, Telegram).
type SecurityNotifyAction struct {
	// Detail — текст события. Пусто — соберётся из события. Понимает те же
	// подстановки, что и фраза озвучки: {camera}, {object}, {name}, {user},
	// {plate}, {time}, {detail}, {card}.
	Detail string `json:"detail,omitempty"`
	// Channels — каналы доставки: telegram, max, push. Пусто — во все
	// включённые каналы по их правилам (как было раньше): сценарий не
	// спорит с настройками каналов, а лишь добавляет событие в их поток.
	// Явно перечисленные каналы — решение сценария: уведомление уйдёт в них
	// даже если тип события выключен в фильтрах канала — оператор настроил
	// его здесь осознанно.
	Channels []string `json:"channels,omitempty"`
	// Attachment — что прикрепить к уведомлению: text — только текст,
	// snapshot — снимок события, clip — видео события, audio — звук
	// сказанной фразы (для сценариев по речи). Пусто — как настроено у
	// канала. В мобильное приложение файл не прикрепляется (там только
	// текст и переход на событие), поэтому для push выбор вложения
	// ни на что не влияет.
	Attachment string `json:"attachment,omitempty"`
}

// Допустимые значения SecurityNotifyAction.Attachment.
//
// Пустая строка означает «как настроено у канала» и замены не даёт:
// сценарий может ничего не указывать и вести себя как раньше.
const (
	NotifyAttachText     = "text"
	NotifyAttachSnapshot = "snapshot"
	NotifyAttachClip     = "clip"
	// NotifyAttachAudio — звук фразы (WAV из журнала звуков). Есть только у
	// сценария по речи: у события детекции никакой фразы нет, и такое
	// вложение молча уходит текстом.
	NotifyAttachAudio = "audio"
)

// Допустимые значения SecurityNotifyAction.Channels.
const (
	NotifyChannelTelegram = "telegram"
	NotifyChannelMax      = "max"
	NotifyChannelPush     = "push"
)

// SecurityPTZAction — поворот камеры в пресет.
type SecurityPTZAction struct {
	CameraID uuid.UUID `json:"camera_id"`
	Preset   string    `json:"preset"`
}

// SecurityWebhookAction — исходящий вебхук подписчикам.
type SecurityWebhookAction struct {
	// Event — тип события для подписчиков, например security.alarm.
	Event string `json:"event,omitempty"`
}

// SecuritySchedule — интервал расписания: какой режим включать и когда.
type SecuritySchedule struct {
	ID       uuid.UUID `json:"id"`
	ModeCode string    `json:"mode_code"`
	// Weekdays — дни недели, 0 = воскресенье … 6 = суббота.
	Weekdays []int `json:"weekdays"`
	// StartTime и EndTime — время в формате "HH:MM". Интервал через полночь
	// (22:00 → 06:00) — штатный случай, а не ошибка ввода.
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	// ExceptDates — дни, когда расписание не работает: "2026-12-31".
	ExceptDates []string  `json:"except_dates"`
	Priority    int       `json:"priority"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
}

// SecurityScheduleRequest — создание и правка интервала.
type SecurityScheduleRequest struct {
	ModeCode    string   `json:"mode_code"`
	Weekdays    []int    `json:"weekdays"`
	StartTime   string   `json:"start_time"`
	EndTime     string   `json:"end_time"`
	ExceptDates []string `json:"except_dates"`
	Priority    int      `json:"priority"`
	Active      *bool    `json:"active,omitempty"`
}
