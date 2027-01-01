package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CameraOSDKey — ключ в cameras.settings, под которым лежит оформление
// наложения на видео.
const CameraOSDKey = "osd"

// CameraTimezoneKey — ключ в cameras.settings с часовым поясом камеры (IANA).
//
// Хранится в settings, чтобы не менять схему БД; пустое значение означает
// использование общего часового пояса сервера.
const CameraTimezoneKey = "timezone"

// ValidateCameraTimezone проверяет корректность имени часового пояса камеры.
//
// Пустая строка разрешена и сбрасывает настройку на пояс сервера. Значение
// "Local" отклоняем: в браузере и SQL оно не переносимо и не даёт понять,
// какой именно пояс подразумевался.
func ValidateCameraTimezone(tz string) error {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return nil
	}
	if strings.EqualFold(tz, "Local") {
		return fmt.Errorf("имя 'Local' не поддерживается, укажите конкретный пояс (например Asia/Yekaterinburg)")
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("неизвестный часовой пояс %q", tz)
	}
	return nil
}

// CameraTimezoneFromSettings извлекает настроенный часовой пояс камеры из settings.
func CameraTimezoneFromSettings(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	raw, ok := settings[CameraTimezoneKey].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(raw)
}

// CameraOSD — что и где показывать поверх живого видео камеры.
//
// Настройка на камеру, а не общая: на одной стене операторам нужны имена,
// на другой — только время; на камере у входа подпись не должна закрывать
// номер машины, а на обзорной — наоборот. Рисуется клиентами, поток не
// перекодируется.
type CameraOSD struct {
	// Enabled — общий выключатель наложения для этой камеры.
	Enabled  bool `json:"enabled"`
	ShowName bool `json:"show_name"`
	ShowTime bool `json:"show_time"`
	// ShowBoxes — рисовать рамки объектов. Сами события при этом пишутся
	// как раньше: настройка влияет только на показ.
	ShowBoxes bool `json:"show_boxes"`
	// Position — угол экрана: tl, tr, bl, br или custom.
	Position string `json:"position"`
	// X, Y — положение в долях кадра (0..1) для Position=custom.
	X float64 `json:"x"`
	Y float64 `json:"y"`
	// Size — small, normal или large.
	Size string `json:"size"`
}

// DefaultCameraOSD — оформление по умолчанию.
//
// Совпадает с прежним поведением клиентов: имя, время и рамки видны в
// левом верхнем углу. Обновление сервера не должно менять вид стены само
// по себе — иначе на объекте заметят это раньше, чем прочитают журнал.
func DefaultCameraOSD() CameraOSD {
	return CameraOSD{
		Enabled:   true,
		ShowName:  true,
		ShowTime:  true,
		ShowBoxes: true,
		Position:  "tl",
		X:         0.02,
		Y:         0.02,
		Size:      "normal",
	}
}

// NormalizeCameraOSD приводит значения к допустимым.
//
// Нужен и при сохранении, и при чтении: в старых записях полей нет вовсе,
// а пустая строка положения означала бы «неизвестно куда рисовать».
func NormalizeCameraOSD(in CameraOSD) CameraOSD {
	switch in.Position {
	case "tl", "tr", "bl", "br", "custom":
	default:
		in.Position = "tl"
	}
	switch in.Size {
	case "small", "normal", "large":
	default:
		in.Size = "normal"
	}
	in.X = clamp01(in.X)
	in.Y = clamp01(in.Y)
	return in
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ValidateCameraOSD проверяет то, что нельзя молча исправить.
func ValidateCameraOSD(in CameraOSD) error {
	switch in.Position {
	case "tl", "tr", "bl", "br", "custom":
	default:
		return fmt.Errorf("position must be one of: tl, tr, bl, br, custom")
	}
	switch in.Size {
	case "small", "normal", "large":
	default:
		return fmt.Errorf("size must be one of: small, normal, large")
	}
	if in.Position == "custom" && (in.X < 0 || in.X > 1 || in.Y < 0 || in.Y > 1) {
		return fmt.Errorf("x and y must be between 0 and 1")
	}
	return nil
}

// CameraOSDFromSettings достаёт наложение из JSONB-поля settings.
//
// Нет ключа или он битый — возвращаются значения по умолчанию: камера не
// должна остаться без наложения из-за одной испорченной записи.
func CameraOSDFromSettings(settings map[string]any) CameraOSD {
	out := DefaultCameraOSD()
	if settings == nil {
		return out
	}
	raw, ok := settings[CameraOSDKey]
	if !ok || raw == nil {
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out
	}
	// Разбираем ПОВЕРХ значений по умолчанию: если в сохранённой записи
	// нет, например, show_time, оно останется включённым, а не станет false.
	if err := json.Unmarshal(b, &out); err != nil {
		return DefaultCameraOSD()
	}
	return NormalizeCameraOSD(out)
}

// Camera — модель камеры
// CameraStreamInfo — готовый внешний RTSP-адрес камеры.
//
// Отдаётся только по запросу `GET /api/v1/cameras?streams=1`: в обычном
// списке камер пароль внешнего RTSP не нужен, а нативные клиенты
// (OpenIPC Viewer и подобные) не должны собирать адрес сами — порт,
// смещение канала и учётные данные приходят готовыми.
type CameraStreamInfo struct {
	// Port — порт внешнего RTSP-прокси сервера.
	Port int `json:"port"`
	// Channel — номер канала, назначенный камере (как в карточке).
	Channel int `json:"channel"`
	// Username и Password — учётные данные внешнего доступа (одни на сервер).
	Username string `json:"username"`
	Password string `json:"password"`
	// MainURL и SubURL — полные адреса с учётными данными внутри.
	MainURL string `json:"main_url"`
	SubURL  string `json:"sub_url"`
}

type Camera struct {
	ID         uuid.UUID `json:"id"`
	Name       string    `json:"name"`
	RTSPUrl    string    `json:"rtsp_url"`
	MainStream string    `json:"main_stream,omitempty"` // rtsp://.../stream=0
	SubStream  string    `json:"sub_stream,omitempty"`  // rtsp://.../stream=1
	IP         string    `json:"ip,omitempty"`          // 192.168.1.75
	MAC        string    `json:"mac,omitempty"`
	Firmware   string    `json:"firmware,omitempty"`
	// Vendor — производитель камеры. Определяет, какие разделы карточки
	// имеют смысл: настройки OpenIPC доступны только на OpenIPC, у чужих
	// производителей их показывать нельзя, иначе оператор будет искать
	// настройку, которой нет.
	//
	// Пустое значение означает «не определено» и трактуется как чужой
	// производитель: показывать лишнее опаснее, чем показать меньше.
	Vendor Vendor     `json:"vendor"`
	SiteID *uuid.UUID `json:"site_id,omitempty"`
	WGIP   string     `json:"wg_ip,omitempty"`
	Status string     `json:"status"` // online, offline, recording
	PTZ    bool       `json:"ptz"`    // поддерживает ли камера поворот (ONVIF PTZ)
	// Enabled — камера включена в работу. Выключенная остаётся в списке
	// (со своей историей и настройками), но к ней не обращаются: поток не
	// поднимается, детекция и запись не идут, мониторинг не считает её
	// пропавшей. Нужно для камер на ремонте и для ограничения нагрузки
	// при испытаниях.
	Enabled bool `json:"enabled"`
	// ChannelNumber — номер канала для внешнего RTSP-доступа. В адресе
	// потока он идёт со смещением на минус один: канал 1 это cameras/0.
	// nil означает, что канал не назначен и камера по внешнему адресу
	// недоступна.
	ChannelNumber *int           `json:"channel_number,omitempty"`
	HWInfo        map[string]any `json:"hw_info,omitempty"`
	Settings      map[string]any `json:"settings,omitempty"`
	// OSD — наложение на видео этой камеры: что показывать и где.
	// Отдаётся клиентам готовым, чтобы каждому не разбирать settings.
	OSD CameraOSD `json:"osd"`
	// Timezone — часовой пояс камеры (IANA, например Asia/Yekaterinburg).
	// Нужен, когда камера стоит в другом регионе или оператор смотрит архив
	// из другого пояса: шкала и время архива ориентируются на пояс камеры,
	// а не на локальное время браузера. Пусто — используется пояс сервера.
	Timezone string `json:"timezone,omitempty"`
	// Stream — внешние RTSP-адреса. Только при `?streams=1`; nil означает
	// «камере не назначен номер канала» либо ответ обычный.
	Stream    *CameraStreamInfo `json:"stream,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// Site — объект размещения камер
type Site struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Address   string    `json:"address,omitempty"`
	WGPubKey  string    `json:"wg_pubkey,omitempty"`
	WGIP      string    `json:"wg_ip,omitempty"`
	Timezone  string    `json:"timezone"`
	CreatedAt time.Time `json:"created_at"`
}

// DetectionEvent — событие AI-детекции
type DetectionEvent struct {
	ID          uuid.UUID `json:"id"`
	CameraID    uuid.UUID `json:"camera_id"`
	CameraName  string    `json:"camera_name,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
	ObjectClass string    `json:"object_class"` // person, car, truck, dog...
	// EventKind — что это за событие: object, line, face, plate (далее
	// abandoned, removed, smoke). Отдельно от ObjectClass: «person» — это
	// класс, а «line» и «plate» — тип события, и в одной колонке они путали
	// фильтры.
	EventKind     string             `json:"event_kind,omitempty"`
	Confidence    float64            `json:"confidence"`
	BBox          map[string]float64 `json:"bbox,omitempty"` // x, y, w, h
	TrackID       *int               `json:"track_id,omitempty"`
	SnapshotPath  string             `json:"snapshot_path,omitempty"`
	ThumbnailPath string             `json:"thumbnail_path,omitempty"`
	Metadata      map[string]any     `json:"metadata,omitempty"`
	// Результат сравнения со справочником известных лиц и номеров.
	MatchType   MatchType  `json:"match_type"`
	MatchedID   *uuid.UUID `json:"matched_id,omitempty"`
	MatchedName string     `json:"matched_name,omitempty"`
	// Caption — описание кадра зрячей моделью. Пусто, если подписи
	// выключены или модель ещё не обработала событие.
	Caption string `json:"caption,omitempty"`
	// Triggers — все срабатывания этого события, от важного к общему:
	// номер, лицо, пересечение линии, класс объекта. Одно событие часто
	// вызвано сразу несколькими (человек и его лицо, машина и её номер), и
	// журнал должен показывать их все, а не только главное.
	Triggers []EventTrigger `json:"triggers,omitempty"`
	// Protected — событие защищено от удаления: оператор пометил его как
	// нужное, и ни очистка по сроку, ни ручное удаление его не трогают.
	Protected bool `json:"protected"`
}

// ACSEvent — событие СКУД
type ACSEvent struct {
	ID           uuid.UUID      `json:"id"`
	ControllerID uuid.UUID      `json:"controller_id"`
	DoorID       string         `json:"door_id"`
	EventType    string         `json:"event_type"` // access_granted, access_denied, door_forced
	CardNumber   string         `json:"card_number,omitempty"`
	UserID       *uuid.UUID     `json:"user_id,omitempty"`
	Timestamp    time.Time      `json:"timestamp"`
	CameraID     *uuid.UUID     `json:"camera_id,omitempty"`
	SnapshotPath string         `json:"snapshot_path,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`

	// MediaType — что снято по этому событию: snapshot или clip.
	// Пусто, если съёмка не выполнялась.
	MediaType string `json:"media_type,omitempty"`
	// RecordingID ссылается на запись архива: по нему из журнала СКУД
	// открывается видео события.
	RecordingID *uuid.UUID `json:"recording_id,omitempty"`
	// CardName — имя владельца карты, подставленное при выдаче.
	// В БД не хранится: это расшифровка для интерфейса.
	CardName string `json:"card_name,omitempty"`
}

// ACSController — контроллер СКУД
type ACSController struct {
	ID          uuid.UUID      `json:"id"`
	Name        string         `json:"name"`
	Vendor      string         `json:"vendor"` // hikvision, dahua, promwad, skud, z5r
	IP          string         `json:"ip"`
	Port        int            `json:"port"`
	Credentials map[string]any `json:"-"`
	SiteID      *uuid.UUID     `json:"site_id,omitempty"`
	Status      string         `json:"status"` // online, offline
	Config      map[string]any `json:"config,omitempty"`

	// CameraID — камера, наблюдающая за проёмом. Съёмка по событиям
	// доступа возможна только при заданной камере.
	CameraID *uuid.UUID `json:"camera_id,omitempty"`
	// CaptureMode: off — не снимать, snapshot — один кадр, clip — видео.
	CaptureMode string `json:"capture_mode"`
	// CaptureEvents — события доступа, по которым идёт съёмка.
	// Пустой список означает «на все события».
	CaptureEvents []string `json:"capture_events"`
	// ClipSeconds — длительность клипа при CaptureMode = clip.
	ClipSeconds int `json:"clip_seconds"`

	CreatedAt time.Time `json:"created_at"`
}

// KeyType — назначение ключа доступа.
//
// У контроллеров IronLogic ключ несёт не только «кому можно», но и «для
// чего он». Это не украшение: мастер-ключом программируют контроллер,
// и он не должен открывать дверь, а ключ-переключатель меняет режим
// работы устройства.
//
// Значения совпадают с тем, как их называет веб-интерфейс контроллера
// и вендорская программа, чтобы оператор видел одни и те же слова
// в обоих местах.
type KeyType string

const (
	// KeyTypeSimple — обычный пропуск. Открывает дверь по правам владельца.
	KeyTypeSimple KeyType = "simple"
	// KeyTypeMaster — служебный ключ программирования. Меняет настройки
	// и записывает другие ключи; проход по нему не открывается.
	KeyTypeMaster KeyType = "master"
	// KeyTypeBlocking — ключ-переключатель режима (например блокировки).
	// В обычном состоянии работает и как пропуск.
	KeyTypeBlocking KeyType = "blocking"
)

// IsValid сообщает, известно ли такое назначение ключа.
//
// Проверка нужна на входе API: тип приходит строкой из интерфейса,
// и опечатка в ней должна быть отклонена с понятной ошибкой, а не
// превратиться в ключ, который контроллер откажется принять.
func (t KeyType) IsValid() bool {
	switch t {
	case KeyTypeSimple, KeyTypeMaster, KeyTypeBlocking:
		return true
	}
	return false
}

// NormalizeKeyType приводит пустое значение к обычному пропуску.
//
// Пусто приходит от старых клиентов и из запросов, где поле не заполнено.
// Считать это ошибкой нельзя: раньше поля не было вовсе, и требовать его
// теперь значило бы сломать работающие интеграции.
func NormalizeKeyType(t KeyType) KeyType {
	if t == "" {
		return KeyTypeSimple
	}
	return t
}

// Title возвращает название типа по-русски для интерфейса.
func (t KeyType) Title() string {
	switch t {
	case KeyTypeMaster:
		return "мастер"
	case KeyTypeBlocking:
		return "блокирующий"
	case KeyTypeSimple:
		return "простой"
	}
	return string(t)
}

// ACSCard — карта доступа.
//
// Пара facility+card — это содержимое кода карты: facility занимает
// старшие байты, номер карты — младшие. Именно эта пара, а не отдельный id,
// идентифицирует карту на контроллере.
//
// Размеры полей зависят от контроллера. Классический Wiegand-26 даёт
// facility 8 бит и номер 16 бит, а Z5R WEB BT работает с шестибайтовым
// кодом — facility 16 бит и номер 32 бита. Поэтому в базе поля шире:
// сузить их значило бы отсечь карты, которые контроллер принимает.
type ACSCard struct {
	// ID заполнен только у карт, хранящихся на сервере. У карт, прочитанных
	// прямо с контроллера, он пустой: там карта адресуется парой
	// facility+card.
	ID           uuid.UUID `json:"id,omitempty"`
	ControllerID uuid.UUID `json:"controller_id"`
	Facility     int       `json:"facility"`
	CardNumber   int64     `json:"card"`
	// Name — ФИО владельца карты. Хранится одной строкой, а не тремя
	// полями: на проходной важно, как человека называть, а не из каких
	// частей состоит его имя. Разделение фамилии и имени потребовало бы
	// правил для отчеств и составных фамилий, а пользы не даёт.
	//
	// Оставлено для совместимости и как быстрый показ имени в списках.
	// Источник истины — владелец карты (HolderID): у человека может быть
	// несколько носителей, и сведения о нём живут в отдельной таблице.
	Name  string `json:"name"`
	Group string `json:"group,omitempty"`

	// HolderID — владелец карты. Пусто, если карта ещё не назначена:
	// такие карты видны в списке и ждут привязки к человеку.
	HolderID *uuid.UUID `json:"holder_id,omitempty"`

	// Position — должность владельца: «Электрик», «Бухгалтер».
	Position string `json:"position,omitempty"`

	// AccessLevel — уровень доступа. Номер права прохода, смысл задаёт
	// оператор: в схеме нет списка значений, потому что на разных объектах
	// уровни разные, и вписывать их в код значило бы привязать систему
	// к одной установке.
	AccessLevel int `json:"access_level"`

	// PhotoPath — фотография владельца. Формат "minio:<key>" или
	// "local:<абсолютный путь>", как у эталонных снимков лиц.
	//
	// Хранится путь, а не двоичные данные: снимки по 200–500 КБ на
	// несколько сотен карт превратили бы базу в архив изображений.
	PhotoPath string `json:"photo_path,omitempty"`

	// Access: 0 — постоянный доступ, 1 — только по расписанию.
	Access int  `json:"access"`
	Active bool `json:"active"`

	// KeyType — назначение ключа: обычный пропуск, служебный мастер-ключ
	// или ключ-переключатель режима.
	//
	// Хранится отдельно от Active, потому что это разные вопросы.
	// Active отвечает «пускать ли этого человека», а KeyType — «для чего
	// этот ключ вообще». Мастер-ключ обязан быть активным, иначе им
	// нельзя программировать контроллер, но дверь он при этом не открывает.
	// Пока типа не было, такие ключи заводили обычными, и они либо не
	// выполняли служебную роль, либо пускали в помещение.
	KeyType KeyType `json:"key_type"`

	// Index — смещение карты внутри пачки, прочитанной с контроллера.
	//
	// Служебное поле времени сборки, в базе не хранится и в JSON не
	// выводится. Нужно потому, что контроллер отдаёт базу пачками по 11
	// карт с указанием позиции только первой: без смещения карты из
	// разных пачек не выстроить в исходном порядке.
	Index int `json:"-"`

	// SyncPending — карта изменена и ждёт выгрузки на контроллер.
	//
	// Нужен, чтобы не переписывать всю базу на устройстве при каждом
	// изменении: контроллер подключён по Wi-Fi, и полная выгрузка сотен
	// карт занимает время, в течение которого связь может пропасть.
	SyncPending bool `json:"sync_pending"`
}

// Recording — запись видео
type Recording struct {
	ID         uuid.UUID `json:"id"`
	CameraID   uuid.UUID `json:"camera_id"`
	CameraName string    `json:"camera_name,omitempty"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time"`
	// В API поле называется duration (см. handlers/recordings.go),
	// тег оставлен для обратной совместимости старых клиентов.
	Duration       float64 `json:"duration_sec"`
	FilePath       string  `json:"file_path"`
	FileSize       int64   `json:"file_size"`
	Resolution     string  `json:"resolution,omitempty"`
	Codec          string  `json:"codec,omitempty"`
	EventTriggered bool    `json:"event_triggered"`
	// TriggerType — что вызвало запись: manual, always, object, line, face, plate.
	// Без этого в архиве неясно, почему запись появилась.
	TriggerType TriggerType `json:"trigger_type"`
	// TriggerDetail — расшифровка триггера: класс объекта, имя человека, номер авто.
	TriggerDetail string `json:"trigger_detail,omitempty"`
	// Triggers — все срабатывания, из-за которых собрана запись. Клип по
	// событию «человек с лицом и номером» объясняется тремя причинами сразу,
	// а trigger_type хранит только главную — для уведомлений и интеграций.
	Triggers []EventTrigger `json:"triggers,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	// Protected — запись защищена от удаления: очистка по сроку и по месту
	// на диске её не трогает, ручное удаление запрещено.
	Protected bool `json:"protected"`
}

// User — пользователь системы
type User struct {
	ID           uuid.UUID      `json:"id"`
	Username     string         `json:"username"`
	PasswordHash string         `json:"-"`
	Role         string         `json:"role"` // admin, operator, viewer
	Permissions  map[string]any `json:"permissions,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`

	// Blocked — доступ закрыт администратором.
	//
	// Проверяется при входе и на каждом запросе, а не только при выдаче
	// токена: токен живёт сутки, и без проверки на каждом запросе снятие
	// блокировки в интерфейсе не имело бы смысла.
	Blocked bool `json:"blocked"`
	// BlockedUntil — до какого времени закрыт доступ. Пусто — бессрочно.
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`
	// BlockReason — почему закрыт доступ (необязательно).
	//
	// Нужна, чтобы при разборе не приходилось спрашивать коллег: карточка
	// сама объясняет, что случилось.
	BlockReason string `json:"block_reason,omitempty"`

	// WebAccess и AppAccess — куда этой учётной записи можно входить.
	//
	// Два отдельных флага, а не один «тип клиента»: случай «только
	// веб-интерфейс» (дежурный за компьютером) и «только приложение»
	// (сотрудник с телефоном) равноправны.
	WebAccess bool `json:"web_access"`
	AppAccess bool `json:"app_access"`

	// SipNumber — внутренний номер SIP, закреплённый за учётной записью.
	//
	// В таблице users его нет: номер хранится отдельно (user_sip_numbers) и
	// заполняется сервисом при чтении списка. Пусто — телефония не настроена
	// или номер ещё не выдан (выдаётся сам при первом входе в приложение).
	SipNumber string `json:"sip_number,omitempty"`

	// LastSeenAt — когда учётная запись последний раз обращалась к серверу.
	//
	// Пусто — с момента появления отметки человек ещё не работал (или
	// учётной записью никогда не пользовались).
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`

	// Online — работает ли человек прямо сейчас.
	//
	// Вычисляется при выдаче списка и не хранится: online — это либо свежая
	// отметка активности, либо живая регистрация его линии SIP в Asterisk.
	Online bool `json:"online"`
}

// --- Входные DTO ---

// --- Настройки AI-детекции ---

// Point — точка в нормализованных координатах кадра (0..1)
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// DetectionSettings — настройки детекции для одной камеры.
type DetectionSettings struct {
	CameraID uuid.UUID `json:"camera_id"`
	Enabled  bool      `json:"enabled"`
	// Классы объектов COCO: person, car, truck, bus, motorcycle, bicycle...
	ObjectClasses []string `json:"object_classes"`
	MinConfidence float64  `json:"min_confidence"`
	// DetectTypes: object, line, face, plate
	DetectTypes []string `json:"detect_types"`
	// Zone — полигон зоны детекции; пустой = весь кадр
	Zone []Point `json:"zone"`
	// IgnoreZones — полигоны, внутри которых объекты не считаются.
	//
	// Отдельно от Zone: там «искать только здесь», а здесь «здесь не искать».
	// Накладывать чёрные зоны по одной проще, чем перерисовывать один
	// сложный белый полигон при каждом изменении сцены.
	IgnoreZones [][]Point `json:"ignore_zones"`
	// Line — линия для подсчёта пересечений (2 точки); пустая = выключено
	Line          []Point `json:"line"`
	LineDirection string  `json:"line_direction"` // both, forward, backward
	SaveSnapshots bool    `json:"save_snapshots"`
	RecordMode    string  `json:"record_mode"` // off, always, event
	PrebufferSec  int     `json:"prebuffer_sec"`
	PostbufferSec int     `json:"postbuffer_sec"`
	CooldownSec   int     `json:"cooldown_sec"`
	// PlateZone — область поиска номеров (полигон в 0..1).
	// Нужна, чтобы OCR не хватал OSD-меню камеры и надписи в углах кадра.
	PlateZone []Point `json:"plate_zone"`
	// Правила проверки формата номера: длина и шаблон допустимых символов.
	// Отсекают мусор вида «COMOTO», который OCR принимает за номер.
	PlateMinLength     int     `json:"plate_min_length"`
	PlateMaxLength     int     `json:"plate_max_length"`
	PlatePattern       string  `json:"plate_pattern"`
	PlateMinConfidence float64 `json:"plate_min_confidence"`
	// PlateSource — кто читает номер: сервер, камера или оба.
	//
	// На камерах OpenIPC с прошивкой Ultimate чтение идёт на их NPU:
	// камера отдаёт готовый текст, и серверу остаётся только записать
	// событие. На остальных камерах читает наш OCR.
	PlateSource string `json:"plate_source"`
	// DetectSource — из какого потока камеры брать кадры для детекции.
	//
	// auto — субпоток, а если он отваливается, основной (прежнее
	// поведение); sub — только субпоток: дешевле по процессору и памяти;
	// main — только основной: нужен, когда на субпотоке объекты мелкие и
	// их не разобрать (дальний забор, номера машин).
	DetectSource string    `json:"detect_source"`
	UpdatedAt    time.Time `json:"updated_at"`

	// Фильтры точности: отсекают ложные срабатывания детектора.
	// MinObjectArea — минимальная площадь объекта в долях от площади кадра.
	// Отсекает мелкие рамки, которые YOLO ставит на шум и блики.
	MinObjectArea float64 `json:"min_object_area"`
	// MaxObjectArea — максимальная площадь: защита от «объекта на весь кадр»
	// при смене освещения или запотевании. 1 = без ограничения.
	MaxObjectArea float64 `json:"max_object_area"`
	// MaxAspectRatio — максимальное отношение сторон рамки. Вытянутые рамки
	// обычно оказываются тенями и столбами. 0 = без проверки.
	MaxAspectRatio float64 `json:"max_aspect_ratio"`
	// StaticSeconds — сколько секунд объект должен простоять на месте, чтобы
	// перестать считаться целью. 0 = проверка выключена.
	StaticSeconds float64 `json:"static_seconds"`
	// FaceMinConfidence — порог уверенности человека в кадре для запуска
	// распознавания лиц.
	FaceMinConfidence float64 `json:"face_min_confidence"`
	// FaceRequiresPerson — запускать распознавание лиц только при уверенном
	// человеке в кадре. Без этого модель находит «лица» в текстурах.
	FaceRequiresPerson bool `json:"face_requires_person"`
	// ClassThresholds — порог уверенности отдельно для класса объекта.
	//
	// Один общий порог заставляет выбирать между пропусками и ложными
	// срабатываниями: у кошки и у человека они при одном числе разные.
	// Класс без своей записи считается по MinConfidence.
	ClassThresholds map[string]float64 `json:"class_thresholds"`

	// AbandonedSeconds — сколько секунд предмет должен пролежать на месте,
	// чтобы считаться забытым. 0 — режим выключен (значение по умолчанию:
	// обновление сервера не должно включать новое поведение само).
	AbandonedSeconds int `json:"abandoned_seconds"`
	// AbandonedClasses — какие классы предметов считаются «забываемыми».
	// Пусто при включённом режиме — все классы из ObjectClasses.
	AbandonedClasses []string `json:"abandoned_classes"`

	// VehicleAttributes — считать ли атрибуты машины для номеров этой
	// камеры (марка, модель, кузов, цвет, ракурс, направление, год).
	//
	// Флаг камеры, а не общий: модель mm2 работает по рамке машины и
	// занимает процессор на каждом кадре с номером. Нужна она там, где
	// номер виден крупно и машина стоит или едет медленно, — включать её
	// всему парку значит отнимать кадры у детекции объектов.
	//
	// Это ключ «считать». Второй ключ — «принимать»: он в настройках
	// распознавания (`PlateRecognitionSettings.VehicleAttributes`), и без
	// него сервер атрибуты не сохранит.
	VehicleAttributes bool `json:"vehicle_attributes"`

	// Speed — калибровка оценки скорости машин по двум рубежам на кадре.
	// Пустая (Enabled=false или нет линий/дистанции) — скорость не считается.
	Speed SpeedSettings `json:"speed"`
}

// SpeedSettings — калибровка оценки скорости по двум виртуальным рубежам.
//
// Радара нет, поэтому скорость считается по видео: оператор рисует две
// линии поперёк дороги (в долях кадра, чтобы пережить смену разрешения
// потока) и указывает реальное расстояние между ними по дороге. Детектор
// замечает моменты пересечения каждой линии треком машины и делит
// расстояние на время между ними.
type SpeedSettings struct {
	Enabled bool `json:"enabled"`
	// LineA и LineB — рубежи по две точки в долях кадра.
	LineA []Point `json:"line_a"`
	LineB []Point `json:"line_b"`
	// DistanceM — реальное расстояние между рубежами по дороге, метры.
	DistanceM float64 `json:"distance_m"`
	// MinKMH и MaxKMH — границы правдоподобной скорости. Ноль — значения
	// по умолчанию (5 и 250 км/ч).
	MinKMH float64 `json:"min_kmh"`
	MaxKMH float64 `json:"max_kmh"`
}

// UpdateDetectionSettingsRequest — частичное обновление настроек детекции.
// Все поля указатели, чтобы отличать «не передано» от «передать false/0».
type UpdateDetectionSettingsRequest struct {
	Enabled       *bool    `json:"enabled,omitempty"`
	ObjectClasses []string `json:"object_classes,omitempty"`
	MinConfidence *float64 `json:"min_confidence,omitempty"`
	DetectTypes   []string `json:"detect_types,omitempty"`
	Zone          []Point  `json:"zone,omitempty"`
	// IgnoreZones — черные зоны. Без omitempty: пустой массив [] должен
	// доехать до базы как «очистить», а omitempty его выбросил бы.
	IgnoreZones        [][]Point `json:"ignore_zones"`
	Line               []Point   `json:"line,omitempty"`
	LineDirection      *string   `json:"line_direction,omitempty"`
	SaveSnapshots      *bool     `json:"save_snapshots,omitempty"`
	RecordMode         *string   `json:"record_mode,omitempty"`
	PrebufferSec       *int      `json:"prebuffer_sec,omitempty"`
	PostbufferSec      *int      `json:"postbuffer_sec,omitempty"`
	CooldownSec        *int      `json:"cooldown_sec,omitempty"` // Настройки распознавания номеров
	PlateZone          []Point   `json:"plate_zone,omitempty"`
	PlateMinLength     *int      `json:"plate_min_length,omitempty"`
	PlateMaxLength     *int      `json:"plate_max_length,omitempty"`
	PlatePattern       *string   `json:"plate_pattern,omitempty"`
	PlateMinConfidence *float64  `json:"plate_min_confidence,omitempty"`
	// PlateSource — off, server, camera или both. nil = не менять.
	PlateSource *string `json:"plate_source,omitempty"`
	// DetectSource — auto, sub или main. nil = не менять.
	DetectSource *string `json:"detect_source,omitempty"`

	// Фильтры точности. Указатели: nil означает «не менять значение».
	MinObjectArea      *float64 `json:"min_object_area,omitempty"`
	MaxObjectArea      *float64 `json:"max_object_area,omitempty"`
	MaxAspectRatio     *float64 `json:"max_aspect_ratio,omitempty"`
	StaticSeconds      *float64 `json:"static_seconds,omitempty"`
	FaceMinConfidence  *float64 `json:"face_min_confidence,omitempty"`
	FaceRequiresPerson *bool    `json:"face_requires_person,omitempty"`
	// ClassThresholds заменяет пороги по классам целиком (не сливает):
	// иначе снять класс из списка было бы невозможно.
	//
	// Без omitempty намеренно: пустой объект {} должен доехать до базы как
	// «очистить пороги», а omitempty выбросил бы его из запроса.
	ClassThresholds map[string]float64 `json:"class_thresholds"`

	// VehicleAttributes — считать ли атрибуты машины по номерам этой
	// камеры. nil = не менять.
	VehicleAttributes *bool `json:"vehicle_attributes,omitempty"`

	// Забытые предметы. nil = не менять; 0 — выключить режим.
	AbandonedSeconds *int `json:"abandoned_seconds,omitempty"`
	// Пустой массив — осознанное «все классы камеры», поэтому nil
	// (не передано) и [] (очистить) различаем.
	AbandonedClasses *[]string `json:"abandoned_classes,omitempty"`

	// Speed — калибровка оценки скорости машин. nil = не менять; пустой
	// объект {} — снять калибровку совсем.
	Speed *SpeedSettings `json:"speed,omitempty"`
}

// StorageConfig — куда складывать записи и снимки.
type StorageConfig struct {
	// Backend: minio (S3) или local (локальный диск)
	Backend       string `json:"backend"`
	LocalPath     string `json:"local_path"`
	RetentionDays int    `json:"retention_days"`
	// MaxUsedPercent — предел заполнения диска архивом, в процентах (0..99).
	// Ноль — без ограничения: архив растёт, пока хватает места.
	//
	// Глубина хранения в днях ничего не говорит о размере: сутки записи
	// с 27 камер — это десятки гигабайт, и место кончается раньше, чем
	// истечёт срок. 07.12.2026 из-за этого перестала запускаться база:
	// Postgres не смог записать даже postmaster.pid.
	MaxUsedPercent float64 `json:"max_used_percent"`
}

// ServerSettings — глобальные настройки сервера.
type ServerSettings struct {
	Storage       StorageConfig        `json:"storage"`
	Snapshots     StorageConfig        `json:"snapshots"`
	Notifications NotificationSettings `json:"notifications"`
	// Updates — откуда сервер берёт обновления. Отдельная секция, потому
	// что меняется она со страницы сервера, а не из настроек уведомлений.
	Updates UpdateSettings `json:"updates"`
	// Detection — движки видеоаналитики: какие подняты, на чём считать,
	// с какими моделями и порогами.
	//
	// Хранится в базе, а не только в переменных окружения, по двум причинам.
	// Первая: переключение движка требовало правки .env и пересоздания
	// контейнера, чего на установке у заказчика сделать некому. Вторая: эту
	// же секцию читает сам детектор — из неё он узнаёт, чем работать.
	Detection DetectionEnginesSettings `json:"detection"`
	// DetectionRuntime — что детектор доложил о себе при последнем запуске:
	// на каком устройстве он считает на самом деле и какие модели поднял.
	//
	// Пишет только детектор. Интерфейсу это нужно, потому что настройка
	// «видеокарта» может не исполниться (нет драйвера, кончилась память), и
	// тогда оператор должен увидеть это на странице, а не догадываться.
	DetectionRuntime *DetectionRuntimeStatus `json:"detection_runtime,omitempty"`
}

// UpdateSettings — откуда сервер берёт обновления.
//
// Хранится в базе, а не только в переменных окружения установки: адрес
// репозитория и токен оператор должен менять из интерфейса, без правки
// .env и пересоздания контейнеров.
type UpdateSettings struct {
	// RepoURL — адрес репозитория. Пусто — берётся значение, заданное при
	// установке (UPDATE_REPO_URL).
	RepoURL string `json:"repo_url"`
	// Branch — ветка обновлений. Пусто — main.
	Branch string `json:"branch"`
	// Token — токен доступа для приватного репозитория (GitHub, GitVerse,
	// свой Git-сервер).
	//
	// `json:"-"` намеренно: токен не должен утаскиваться наружу вместе с
	// настройками — их читают все, у кого есть право на просмотр страницы.
	// Наружу отдаётся только признак TokenSet, а сам токен получает сервис
	// обновлений и передаёт службе на хосте.
	Token string `json:"-"`
	// TokenSet — задан ли токен. Отдельное поле, потому что самого токена
	// интерфейс не видит: иначе по пустому полю нельзя отличить «токена
	// нет» от «токен есть, но не показан».
	TokenSet bool `json:"token_set"`
}

// UpdateSettingsRequest — что прислал оператор на вкладке обновлений.
type UpdateSettingsRequest struct {
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	// Token: отсутствует — не менять, пустая строка — удалить, иначе —
	// новый токен. Так выглядит обычный разбор формы: пустое поле не
	// должно затирать уже заданный токен, который интерфейс не показывает.
	Token *string `json:"token,omitempty"`
}

// --- Уведомления ---

// TransportDirect отправляет запросы к Telegram напрямую.
// TransportProxy пускает тот же запрос через SOCKS5 (MTProto-прокси).
const (
	TransportDirect = "direct"
	TransportProxy  = "proxy"
)

// NotificationSettings — куда и о чём сообщать.
//
// Настройки хранятся одним объектом, потому что оператор заполняет их
// на одной странице и сохраняет разом; раздельные PATCH по каналам здесь
// только запутали бы.
type NotificationSettings struct {
	Telegram TelegramConfig `json:"telegram"`
	Max      MaxConfig      `json:"max"`
	// Push — уведомления в мобильное приложение через Firebase.
	//
	// Отдельный канал, хотя правила отбора событий те же: у него нет ни
	// чата, ни бота — получатели это зарегистрированные устройства, и
	// включается он независимо от мессенджеров.
	Push PushConfig `json:"push"`
	// System — уведомления о состоянии сервера: пропавшие камеры,
	// перегрузка, нехватка памяти, перегрев. Отдельно от каналов,
	// потому что это сообщения о самом сервере, а не о событиях
	// на камерах, и пороги у них свои.
	System SystemConfig `json:"system"`
	// Majestic — присмотр за стримером и его перезапуск.
	//
	// Отдельная секция, а не часть System: присмотр не только сообщает,
	// но и действует на камеру, и выключается он отдельно. Оператор, которому
	// мешают перезапуски, должен иметь возможность отключить только их,
	// не теряя уведомления о пропавших камерах.
	Majestic MajesticWatchConfig `json:"majestic"`
}

// CommonChannelConfig — поля, общие для каналов уведомлений.
//
// Вынесены отдельно, чтобы правила отбора событий совпадали во всех
// каналах: оператор настраивает «о чём сообщать» один раз и ожидает
// одинакового поведения от Telegram и MAX.
type CommonChannelConfig struct {
	Enabled bool `json:"enabled"`
	// SendSnapshot и SendClip — какие вложения прикладывать.
	SendSnapshot bool `json:"send_snapshot"`
	SendClip     bool `json:"send_clip"`
	// ClipMaxMB — предел размера клипа. Мессенджеры отказывают целиком
	// при превышении, а не отправляют сообщение без видео.
	ClipMaxMB int `json:"clip_max_mb"`
	// Events — типы событий. Пустой список означает «ничего не отправлять»:
	// молчаливое включение всего подряд завалило бы оператора.
	Events []string `json:"events"`
	// Cameras — камеры-источники. Пустой список означает «все камеры».
	Cameras []uuid.UUID `json:"cameras"`
	// MinConfidence отсекает слабые срабатывания детектора.
	MinConfidence float64 `json:"min_confidence"`
	// QuietHours — период молчания: ночные тревоги без нужды будят,
	// но отключить их совсем нельзя — поэтому окно, а не выключатель.
	QuietHoursEnabled bool   `json:"quiet_hours_enabled"`
	QuietHoursFrom    string `json:"quiet_hours_from"`
	QuietHoursTo      string `json:"quiet_hours_to"`
	// RepeatMinutes — пауза между сообщениями об одном и том же.
	RepeatMinutes int `json:"repeat_minutes"`
}

// MaxConfig — канал уведомлений в мессенджере MAX.
type MaxConfig struct {
	CommonChannelConfig
	// BotToken — токен бота из настроек чат-бота в MAX. Секрет.
	BotToken string `json:"bot_token"`
	// ChatID — id чата или канала. Для личного диалога допускается
	// значение с префиксом «u»: MAX различает chat_id и user_id.
	ChatID string `json:"chat_id"`
	// UpdatedAt заполняется при чтении из БД.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Common возвращает общие поля канала MAX.
func (c MaxConfig) Common() CommonChannelConfig {
	return c.CommonChannelConfig
}

// PushConfig — канал уведомлений в мобильное приложение (Firebase).
//
// Получатели здесь не задаются: это все зарегистрированные устройства.
// В настройках остаются только правила отбора событий — те же, что у
// мессенджеров, чтобы «о чём сообщать» настраивалось один раз.
//
// Вложения не отправляются: push несёт короткий текст и данные для
// открытия нужного экрана, а снимок приложение загрузит само по ссылке
// из этих данных.
type PushConfig struct {
	CommonChannelConfig
	// UpdatedAt заполняется при чтении из БД.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Common возвращает общие поля канала push.
func (c PushConfig) Common() CommonChannelConfig {
	return c.CommonChannelConfig
}

// PushToken — устройство, которому можно отправить push-уведомление.
type PushToken struct {
	ID uuid.UUID `json:"id"`
	// UserID — владелец устройства: приложение регистрируется от имени
	// вошедшего пользователя.
	UserID uuid.UUID `json:"user_id"`
	// Token — токен Firebase для этой установки приложения.
	Token      string    `json:"token"`
	Platform   string    `json:"platform"`
	DeviceName string    `json:"device_name"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// Common возвращает общие поля канала Telegram.
//
// Нужен для единого отбора событий: сервис уведомлений работает
// с общим набором полей и не разбирает особенности каждого канала.
func (c TelegramConfig) Common() CommonChannelConfig {
	return CommonChannelConfig{
		Enabled:           c.Enabled,
		SendSnapshot:      c.SendSnapshot,
		SendClip:          c.SendClip,
		ClipMaxMB:         c.ClipMaxMB,
		Events:            c.Events,
		Cameras:           c.Cameras,
		MinConfidence:     c.MinConfidence,
		QuietHoursEnabled: c.QuietHoursEnabled,
		QuietHoursFrom:    c.QuietHoursFrom,
		QuietHoursTo:      c.QuietHoursTo,
		RepeatMinutes:     c.RepeatMinutes,
	}
}

// TelegramConfig — канал уведомлений в Telegram.
type TelegramConfig struct {
	Enabled bool `json:"enabled"`
	// Transport — как соединяться с api.telegram.org: direct или proxy.
	// В России прямой доступ не работает, поэтому через прокси.
	// MTProto-прокси умеет принимать SOCKS5, и этого достаточно для Bot API.
	Transport string `json:"transport"`
	// BotToken — токен бота от @BotFather. Секрет: наружу уходит маской.
	BotToken string `json:"bot_token"`
	// ChatID — куда отправлять: id канала, группы или личный чат.
	// Может быть отрицательным (каналы и группы).
	ChatID string `json:"chat_id"`
	// ProxyURL — адрес прокси в формате socks5://user:pass@host:port.
	ProxyURL string `json:"proxy_url"`
	// SendSnapshot — прикладывать снимок события.
	SendSnapshot bool `json:"send_snapshot"`
	// SendClip — прикладывать видео клипа.
	SendClip bool `json:"send_clip"`
	// ClipMaxMB — предел размера клипа. У Telegram жёсткий лимит на
	// отправку ботом, и превышение даёт не «отправлено без видео»,
	// а полный отказ, поэтому большие клипы пропускаем осознанно.
	ClipMaxMB int `json:"clip_max_mb"`
	// Events — типы событий для отправки: object, line, face, plate, acs, audio.
	// Пустой список означает «ничего не отправлять»: молчаливое включение
	// всего подряд завалило бы оператора сообщениями.
	Events []string `json:"events"`
	// Cameras — камеры-источники. Пустой список означает «все камеры»:
	// чаще всего включают наблюдение целиком, а не по одной.
	Cameras []uuid.UUID `json:"cameras"`
	// MinConfidence отсекает слабые срабатывания детектора.
	MinConfidence float64 `json:"min_confidence"`
	// QuietHours — период молчания. Ночные тревоги без нужды будят,
	// но отключить их совсем нельзя — поэтому окно, а не выключатель.
	QuietHoursEnabled bool   `json:"quiet_hours_enabled"`
	QuietHoursFrom    string `json:"quiet_hours_from"`
	QuietHoursTo      string `json:"quiet_hours_to"`
	// RepeatMinutes — пауза между сообщениями об одном и том же
	// (та же камера, тот же класс). Ноль означает без ограничений.
	RepeatMinutes int `json:"repeat_minutes"`
	// DailyReport — ежедневная сводка о событиях за сутки.
	DailyReport     bool   `json:"daily_report"`
	DailyReportTime string `json:"daily_report_time"`
	// UpdatedAt заполняется при чтении из БД.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// NotificationLogRecord — одна запись журнала отправок.
type NotificationLogRecord struct {
	ID         uuid.UUID  `json:"id"`
	Channel    string     `json:"channel"`
	EventType  string     `json:"event_type"`
	CameraID   *uuid.UUID `json:"camera_id,omitempty"`
	CameraName string     `json:"camera_name"`
	// DedupKey — ключ отсечения повторов. В ответах API не показываем:
	// оператору он ничего не говорит, а журнал с ним разрастается.
	DedupKey  string    `json:"-"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

// Статусы отправки в журнале.
const (
	NotifyStatusSent   = "sent"
	NotifyStatusFailed = "failed"
	NotifyStatusSkip   = "skipped"
)

// EventTypeIntercom — тип события в журнале отправок для уведомлений
// о пропущенных вызовах домофонии.
//
// Отдельный тип, а не «acs» или «audio»: у вызова свой источник (Asterisk),
// а не камера, и в журнале отправок должно быть видно, о чём было сообщение.
const EventTypeIntercom = "intercom"

// --- Звук с камер ---

// AudioSettings — настройки звука для одной камеры.
type AudioSettings struct {
	CameraID uuid.UUID `json:"camera_id"`
	// HasMicrophone — есть ли у камеры микрофон. Если нет, транскодирование
	// звука не запускается: это экономит ресурсы на камерах без звука.
	HasMicrophone bool `json:"has_microphone"`
	// Enabled — включать ли звук в плеере по умолчанию.
	Enabled bool `json:"enabled"`
	// Volume — уровень громкости по умолчанию (0..1).
	Volume float64 `json:"volume"`
	// SourceCodec — исходный кодек камеры: auto, g711, opus, aac.
	SourceCodec string `json:"source_codec"`
	// Transcode — нужно ли перекодировать звук в AAC для браузера.
	Transcode bool `json:"transcode"`
	// DetectAudio — включена ли детекция звуковых событий.
	DetectAudio bool `json:"detect_audio"`
	// DetectSpeech — включено ли распознавание речи (Whisper): текст фраз
	// с микрофона камеры. Отдельный флаг от детекции звука: Whisper
	// заметно дороже классификатора, и включать его надо там, где микрофон
	// рядом с говорящим (домофон, вход), а не на всех камерах сразу.
	DetectSpeech bool `json:"detect_speech"`
	// AudioEvents — классы звуков для поиска (крик, выстрел, стекло).
	AudioEvents []string `json:"audio_events"`
	// AudioThreshold — порог уверенности аудиодетекции (0..1).
	AudioThreshold float64 `json:"audio_threshold"`
	// SpeakerEnabled — разрешена ли передача звука на камеру (динамик).
	SpeakerEnabled bool `json:"speaker_enabled"`
	// SpeakerCodec — кодек для передачи звука на камеру (g711, aac).
	SpeakerCodec string `json:"speaker_codec"`
	// VoiceGatewayEnabled — подключена ли камера к голосовому шлюзу:
	// шлюз забирает список через интеграционный API и поднимает комнату.
	VoiceGatewayEnabled bool `json:"voice_gateway_enabled"`
	// VoiceGatewaySettings — переопределения настроек комнаты (wake-модель,
	// pause endpoint, followup...). Пустой объект означает «всё по
	// умолчанию шлюза»; ключи принадлежат шлюзу, поэтому здесь JSONB, а не
	// колонки.
	VoiceGatewaySettings map[string]any `json:"voice_gateway_settings"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// UpdateAudioSettingsRequest — частичное обновление настроек звука.
type UpdateAudioSettingsRequest struct {
	HasMicrophone  *bool    `json:"has_microphone,omitempty"`
	Enabled        *bool    `json:"enabled,omitempty"`
	Volume         *float64 `json:"volume,omitempty"`
	SourceCodec    *string  `json:"source_codec,omitempty"`
	Transcode      *bool    `json:"transcode,omitempty"`
	DetectAudio    *bool    `json:"detect_audio,omitempty"`
	DetectSpeech   *bool    `json:"detect_speech,omitempty"`
	AudioEvents    []string `json:"audio_events,omitempty"`
	AudioThreshold *float64 `json:"audio_threshold,omitempty"`
	SpeakerEnabled *bool    `json:"speaker_enabled,omitempty"`
	SpeakerCodec   *string  `json:"speaker_codec,omitempty"`
	// Указатели у обоих полей: nil — «не прислали», и только это оставляет
	// прежнее значение. Пустой объект настроек, наоборот, осознанно
	// заменяет накопленные переопределения на пустые.
	VoiceGatewayEnabled  *bool          `json:"voice_gateway_enabled,omitempty"`
	VoiceGatewaySettings map[string]any `json:"voice_gateway_settings,omitempty"`
}

// AudioEvent — событие аудиодетекции (звук, речь).
type AudioEvent struct {
	ID          uuid.UUID `json:"id"`
	CameraID    uuid.UUID `json:"camera_id"`
	CameraName  string    `json:"camera_name,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
	EventClass  string    `json:"event_class"`
	Confidence  float64   `json:"confidence"`
	LoudnessDB  *float64  `json:"loudness_db,omitempty"`
	DurationSec *float64  `json:"duration_sec,omitempty"`
	// Transcript — распознанный текст (для речевых событий).
	Transcript string         `json:"transcript,omitempty"`
	ClipPath   string         `json:"clip_path,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// AudioStatus — сведения о состоянии звука камеры (для интерфейса).
type AudioStatus struct {
	CameraID uuid.UUID `json:"camera_id"`
	// Available — есть ли у камеры звуковая дорожка.
	Available bool `json:"available"`
	// Codec — исходный кодек, определённый автоматически.
	Codec string `json:"codec,omitempty"`
	// Transcoding — идёт ли сейчас перекодирование.
	Transcoding bool `json:"transcoding"`
	// AudioAvailable — есть ли у камеры звук, который можно отдать браузеру.
	// Название без упоминания транспорта: звук идёт внутри основного потока
	// (MSE или WebRTC), а не отдельным HLS-потоком, как было раньше.
	AudioAvailable bool `json:"audio_available"`
	// AudioPath — имя пути go2rtc с готовым для браузера звуком.
	AudioPath string `json:"audio_path,omitempty"`
	// Backchannel — умеет ли камера принимать звук на динамик.
	// Ложь означает, что двусторонняя связь с этой камерой невозможна
	// аппаратно, и кнопку разговора показывать не нужно.
	Backchannel bool `json:"backchannel"`
	// Talking — идёт ли прямо сейчас передача звука на камеру.
	Talking bool `json:"talking"`
}

// AudioClasses — классы звуков, которые умеет различать аудиомодель.
// Используются в интерфейсе как список для выбора.
var AudioClasses = []struct {
	Value string `json:"value"`
	Label string `json:"label"`
}{
	{"speech", "Речь"},
	{"shout", "Крик"},
	{"scream", "Вопль"},
	{"gunshot", "Выстрел"},
	{"glass_break", "Разбитое стекло"},
	{"explosion", "Взрыв"},
	{"dog", "Лай собаки"},
	{"car_alarm", "Автосигнализация"},
	{"alarm", "Сирена"},
	{"music", "Музыка"},
}

// ExpiredItem — запись архива, подлежащая удалению по глубине хранения.
type ExpiredItem struct {
	ID   string
	Path string
	// Size — размер файла по данным БД. Заполняется только выборкой для
	// квоты по объёму: очистке по возрасту он не нужен.
	Size int64
}

// --- Распознавание лиц и автомобильных номеров ---

// MatchType — результат сравнения события со справочником.
type MatchType string

const (
	// MatchUnknown — совпадений в справочнике нет.
	MatchUnknown MatchType = "unknown"
	// MatchKnown — найден в справочнике, не заблокирован.
	MatchKnown MatchType = "known"
	// MatchBlocked — найден и помечен как заблокированный.
	MatchBlocked MatchType = "blocked"
)

// MatchResult — итог сопоставления со справочником.
//
// Объявлен в domain, а не в пакете nats или service: тип используется
// обоими, и общий домен избавляет от дублирования и лишних адаптеров.
type MatchResult struct {
	Type MatchType `json:"type"`
	ID   uuid.UUID `json:"id,omitempty"`
	Name string    `json:"name,omitempty"`
	// UserID и UserName — пользователь сервера, к которому привязан номер
	// в справочнике. nil — номер не привязан: условие сценария «номер
	// пользователя Катя» тогда не выполнено, и важно отличать это от
	// «пользователь без имени».
	UserID   *uuid.UUID `json:"user_id,omitempty"`
	UserName string     `json:"user_name,omitempty"`
	// Similarity — похожесть совпадения со справочником (0..1). Считается
	// только для лица (косинус эмбеддингов); у номера её нет — там
	// совпадение точное. Нужна сценарию: «открывать дверь, только если
	// похожесть выше 0.5», иначе чужой человек с похожестью 0.40
	// открывает калитку.
	Similarity float64 `json:"similarity,omitempty"`
}

// KnownFace — запись справочника известных лиц.
type KnownFace struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Note string    `json:"note"`
	// PhotoPath — эталонный снимок для показа оператору.
	PhotoPath string `json:"photo_path,omitempty"`
	IsBlocked bool   `json:"is_blocked"`
	Enabled   bool   `json:"enabled"`
	// Обращение и привязка к чатам — часть карточки человека. Они нужны
	// голосовому шлюзу, чтобы обращаться к говорящему, и раньше жили
	// в отдельном сервисе, из-за чего карточка была неполной.
	Honorific       string    `json:"honorific,omitempty"`
	TelegramChatIDs string    `json:"telegram_chat_ids,omitempty"`
	TTSVoice        string    `json:"tts_voice,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	// PhotoURL заполняется только в ответе API — ссылка на снимок.
	PhotoURL string `json:"photo_url,omitempty"`
	// HasEmbedding показывает, участвует ли лицо в распознавании.
	// false означает «снимок есть, но биометрия не рассчитана».
	HasEmbedding bool `json:"has_embedding"`
	// VoiceSamples -- сколько голосовых сэмплов у человека. В базе такого
	// поля нет: оно считается по voice_samples и заполняется в ответе API,
	// чтобы карточка не делала отдельный запрос на каждого человека.
	VoiceSamples int `json:"voice_samples"`
	// UserID — пользователь сервера, которому принадлежит лицо. nil —
	// лицо в справочнике есть, но к учётной записи не привязано.
	UserID *uuid.UUID `json:"user_id,omitempty"`
	// UserName — имя пользователя для показа; заполняется чтением из базы
	// (JOIN users), а в таблице лиц хранится только ссылка.
	UserName string `json:"user_name,omitempty"`
}

// KnownPlate — запись справочника известных автомобильных номеров.
type KnownPlate struct {
	ID uuid.UUID `json:"id"`
	// Plate — номер в том виде, как его ввёл пользователь.
	Plate string `json:"plate"`
	// PlateNorm — нормализованный вид, по нему идёт сравнение.
	PlateNorm string    `json:"plate_norm"`
	Owner     string    `json:"owner"`
	Note      string    `json:"note"`
	PhotoPath string    `json:"photo_path,omitempty"`
	IsBlocked bool      `json:"is_blocked"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	PhotoURL  string    `json:"photo_url,omitempty"`
	// UserID — пользователь сервера, которому принадлежит машина. nil —
	// номер в справочнике есть, но к учётной записи не привязан.
	UserID *uuid.UUID `json:"user_id,omitempty"`
	// UserName — имя пользователя для показа; заполняется чтением из базы
	// (JOIN users), в таблице номера хранится только ссылка.
	UserName string `json:"user_name,omitempty"`
}

// CreateKnownFaceRequest — регистрация нового лица.
// Embedding заполняет детектор или бэкенд по загруженному снимку.
type CreateKnownFaceRequest struct {
	Name            string    `json:"name"`
	Note            string    `json:"note,omitempty"`
	IsBlocked       bool      `json:"is_blocked,omitempty"`
	Honorific       string    `json:"honorific,omitempty"`
	TelegramChatIDs string    `json:"telegram_chat_ids,omitempty"`
	TTSVoice        string    `json:"tts_voice,omitempty"`
	Embedding       []float32 `json:"embedding,omitempty"`
	// PhotoBase64 — снимок лица в base64 (без префикса data:image).
	PhotoBase64 string `json:"photo_base64,omitempty"`
	// UserID — пользователь сервера, которому принадлежит лицо. Пусто —
	// лицо не привязано к учётной записи.
	UserID string `json:"user_id,omitempty"`
}

// UpdateKnownFaceRequest — частичное обновление записи справочника лиц.
type UpdateKnownFaceRequest struct {
	Name            *string   `json:"name,omitempty"`
	Note            *string   `json:"note,omitempty"`
	IsBlocked       *bool     `json:"is_blocked,omitempty"`
	Honorific       *string   `json:"honorific,omitempty"`
	TelegramChatIDs *string   `json:"telegram_chat_ids,omitempty"`
	TTSVoice        *string   `json:"tts_voice,omitempty"`
	Enabled         *bool     `json:"enabled,omitempty"`
	Embedding       []float32 `json:"embedding,omitempty"`
	PhotoBase64     *string   `json:"photo_base64,omitempty"`
	// UserID — строка, как и у номеров: пустая строка значит «отвязать»,
	// отсутствие поля — «не менять».
	UserID *string `json:"user_id,omitempty"`
}

// CreateKnownPlateRequest — добавление номера в справочник.
type CreateKnownPlateRequest struct {
	Plate       string `json:"plate"`
	Owner       string `json:"owner,omitempty"`
	Note        string `json:"note,omitempty"`
	IsBlocked   bool   `json:"is_blocked,omitempty"`
	PhotoBase64 string `json:"photo_base64,omitempty"`
	// UserID — пользователь сервера, которому принадлежит машина. Пусто —
	// номер не привязан к учётной записи.
	UserID string `json:"user_id,omitempty"`
}

// UpdateKnownPlateRequest — частичное обновление записи справочника номеров.
type UpdateKnownPlateRequest struct {
	Plate     *string `json:"plate,omitempty"`
	Owner     *string `json:"owner,omitempty"`
	Note      *string `json:"note,omitempty"`
	IsBlocked *bool   `json:"is_blocked,omitempty"`
	Enabled   *bool   `json:"enabled,omitempty"`
	// UserID — строка, а не uuid: пустая строка значит «отвязать», а
	// отсутствие поля — «не менять». Указатель на uuid не отличил бы
	// «очистить» от «не прислали», и отвязать номер через интерфейс было бы
	// нельзя.
	UserID *string `json:"user_id,omitempty"`
}

// FaceRecognitionSettings — настройки распознавания лиц (server_settings.face_recognition).
type FaceRecognitionSettings struct {
	Enabled bool `json:"enabled"`
	// Threshold — порог схожести: больше значение — строже сравнение.
	Threshold float64 `json:"threshold"`
	// SnapshotUnknown — сохранять ли снимки неопознанных лиц.
	SnapshotUnknown bool `json:"snapshot_unknown"`
	// AlertBlocked — помечать события с заблокированными лицами как тревожные.
	AlertBlocked bool `json:"alert_blocked"`
}

// PlateRecognitionSettings — настройки распознавания номеров (server_settings.plate_recognition).
type PlateRecognitionSettings struct {
	Enabled bool `json:"enabled"`
	// Threshold — минимальная уверенность OCR.
	Threshold float64 `json:"threshold"`
	// Region — регион/страна для формата номеров (ru, by, kz...).
	Region string `json:"region"`
	// ValidateFormat включает проверку формата номера (длина + шаблон).
	// Без неё OCR сохраняет мусор вроде «COMOTO» с OSD-меню камеры.
	ValidateFormat bool `json:"validate_format"`
	// MinLength и MaxLength — допустимая длина номера в символах.
	MinLength int `json:"min_length"`
	MaxLength int `json:"max_length"`
	// SnapshotUnknown — сохранять ли снимки нераспознанных номеров.
	SnapshotUnknown bool `json:"snapshot_unknown"`
	// AlertBlocked — помечать события с заблокированными номерами как тревожные.
	AlertBlocked bool `json:"alert_blocked"`

	// VehicleAttributes — принимать ли атрибуты машины, которые детектор
	// считает по рамке и присылает вместе с номером: марку, модель, тип
	// кузова, цвет, ракурс, направление и год.
	//
	// Выключено — атрибуты из события выбрасываются целиком, в журнал и в
	// поиск они не попадают. Такой выключатель нужен не ради экономии
	// места: это оценки модели на кадре, и на слабых камерах оператор может
	// предпочесть «не знать», чем видеть ошибочную марку.
	VehicleAttributes bool `json:"vehicle_attributes"`
	// VehicleMinConfidence — ниже этого порога атрибут отбрасывается.
	//
	// Порог свой, отдельный от PLATE_MM2_THRESHOLD в детекторе: там гейт
	// решает, что публиковать, а здесь — что принимать на хранение. По
	// умолчанию 0 — берём всё, что пришло, потому что сырые оценки уже
	// отфильтрованы гейтом марки на стороне движка.
	VehicleMinConfidence float64 `json:"vehicle_min_confidence"`
}

// RecognitionSettings — общие настройки распознавания.
type RecognitionSettings struct {
	Faces  FaceRecognitionSettings  `json:"faces"`
	Plates PlateRecognitionSettings `json:"plates"`
	Voices VoiceRecognitionSettings `json:"voices"`
}

// UpdateRecognitionSettingsRequest — частичное обновление настроек распознавания.
type UpdateRecognitionSettingsRequest struct {
	Faces  *FaceRecognitionSettings  `json:"faces,omitempty"`
	Plates *PlateRecognitionSettings `json:"plates,omitempty"`
	Voices *VoiceRecognitionSettings `json:"voices,omitempty"`
}

// VoiceRecognitionSettings — узнавание говорящего по отпечатку голоса
// (server_settings.voice_recognition).
type VoiceRecognitionSettings struct {
	Enabled bool `json:"enabled"`
	// Threshold — минимальный косинус вектора фразы с эталоном голоса.
	//
	// Замер 31.12.2026 (CAM++, синтез, 3 голоса × 3 фразы по 2–3 с):
	// один голос, разные фразы — 0.64–0.83, разные голоса — 0.11–0.56.
	// По нему и выбран 0.6: все «свои» пары проходят, все «чужие» — нет.
	// На коротких фразах (около секунды) вектор слабее и свой голос может
	// не дотянуть — поэтому голос это подсказка и условие сценария, а не
	// единственная проверка для двери.
	Threshold float64 `json:"threshold"`
}

// VoicePrint — эталон голоса человека: вектор говорящего, по которому
// сервер отвечает на вопрос «кто сказал».
//
// Живёт по той же логике, что и лицо в справочнике: имя, необязательный
// пользователь сервера (по нему работают условия сценария) и вектор.
// Сам вектор в список не отдаётся — он нужен только сравнению.
type VoicePrint struct {
	ID       uuid.UUID  `json:"id"`
	Name     string     `json:"name"`
	UserID   *uuid.UUID `json:"user_id,omitempty"`
	UserName string     `json:"user_name,omitempty"`
	// FaceID — карточка человека в единой картотеке (known_faces). По ней
	// эталоны группируются при распознавании: несколько отпечатков одного
	// человека сравниваются с пробой центроидом группы, а не поодиночке,
	// иначе один неудачный эталон (эхо, дальняя камера) уводит совпадение
	// к чужому человеку с более «громким» вектором.
	FaceID *uuid.UUID `json:"face_id"`
	// FaceName — имя карточки лица из JOIN при выборке: его не хранят в
	// voice_prints, чтобы переименование карточки было видно сразу.
	FaceName string `json:"face_name,omitempty"`
	Model    string `json:"model"`
	Enabled  bool   `json:"enabled"`
	// Embedding — сам вектор говорящего. В JSON не отдаётся: он нужен
	// только сравнению и записи эталона.
	Embedding []float32 `json:"-"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateVoicePrintRequest — записать эталон голоса по событию речи:
// «это сказал himik». Вектор берётся у самого события.
type CreateVoicePrintRequest struct {
	EventID uuid.UUID  `json:"event_id"`
	Name    string     `json:"name"`
	UserID  *uuid.UUID `json:"user_id,omitempty"`
	// FaceID — карточка человека в единой картотеке: по ней эталон
	// попадёт в группу своего человека при распознавании.
	FaceID *uuid.UUID `json:"face_id"`
}

// UpdateVoicePrintRequest — переименовать эталон голоса и привязать его
// к учётной записи (или отвязать: user_id = null) и/или к карточке
// человека (face_id = null — отвязать). Вектор не меняется: голос —
// это звук, а не подпись.
//
// Enabled — указатель намеренно: nil значит «поле не прислали, не
// трогать», а false — выключить эталон. У user_id/face_id такой
// семантики нет, там nil очищает привязку, как было принято раньше.
type UpdateVoicePrintRequest struct {
	Name    string     `json:"name"`
	UserID  *uuid.UUID `json:"user_id"`
	FaceID  *uuid.UUID `json:"face_id"`
	Enabled *bool      `json:"enabled"`
}

// TriggerType — причина, по которой была создана запись архива.
type TriggerType string

const (
	// TriggerManual — запись запущена оператором вручную.
	TriggerManual TriggerType = "manual"
	// TriggerAlways — непрерывная запись по расписанию.
	TriggerAlways TriggerType = "always"
	// TriggerObject — обнаружен объект заданного класса.
	TriggerObject TriggerType = "object"
	// TriggerLine — объект пересёк заданную линию.
	TriggerLine TriggerType = "line"
	// TriggerFace — распознано лицо.
	TriggerFace TriggerType = "face"
	// TriggerPlate — распознан автомобильный номер.
	TriggerPlate TriggerType = "plate"
	// TriggerACS — запись создана по событию доступа СКУД.
	// Причина внешняя по отношению к видеоаналитике: сработал считыватель,
	// кнопка выхода или датчик двери.
	TriggerACS TriggerType = "acs"
	// TriggerExternal — запись создана по внешнему сигналу: открытие ворот,
	// шлейф, событие Home Assistant или другой системы.
	//
	// Отдельно от object: в кадре могло не быть ничего, и по одной записи
	// архива должно быть видно, что её вызвало.
	TriggerExternal TriggerType = "external"
	// TriggerSpeech — запись вызвана сказанной фразой: сценарий по речи
	// попросил клип вокруг момента, когда её услышали. Отдельно от object:
	// в кадре при этом могло не быть никого, и архив должен показывать
	// причину записи честно.
	TriggerSpeech TriggerType = "speech"
	// TriggerSpeed — событие замера скорости: машина прошла оба
	// виртуальных рубежа камеры, и скорость посчитана.
	//
	// Отдельный триггер, а не detail к object: у события скорости своё
	// число в метаданных, а сценарии («машина быстрее 60 км/ч») должны
	// отличаться от обычной детекции машины — так же, как пересечение
	// линии отличается от обычной детекции человека.
	TriggerSpeed TriggerType = "speed"
)

// ObjectClassExternal — класс события для внешнего сигнала.
//
// Внешний сигнал идёт тем же путём, что и детекция (архив, лента,
// уведомления, вебхуки), поэтому ему нужен класс. Значение зарезервировано:
// детектор такое имя класса не выдаёт.
const ObjectClassExternal = "external"

// ObjectClassACS — класс события для прохода по СКУД.
//
// Нужен, чтобы правило могло отличить «человек в кадре» от «человек
// приложил карту»: во втором случае событие приходит из журнала
// контроллера, а не из видеоаналитики, и условия у него другие — тип
// события доступа и известность карты, а не класс объекта.
const ObjectClassACS = "acs"

// ObjectClassSpeech — класс события для распознанной речи.
//
// По нему правило понимает, что повод — сказанная фраза, а не объект в
// кадре: у такого события нет ни рамки, ни совпадения со справочником,
// зато есть текст (SpeechText), по которому сравниваются стоп-слова.
// Значение зарезервировано: детектор такое имя класса не выдаёт.
const ObjectClassSpeech = "speech"

// EventTrigger — одно срабатывание события.
//
// Массив таких записей хранится у события и у записи архива: подробности
// (имя человека, номер машины, направление пересечения) нужны журналу, а
// тип — фильтрам и поиску.
type EventTrigger struct {
	Type   TriggerType `json:"type"`
	Detail string      `json:"detail,omitempty"`
}

// TelegramBotSettings — настройки голосового общения с системой в Telegram.
//
// Отдельная секция, а не часть TelegramConfig: канал уведомлений отвечает
// за тревоги, а это разговор — у него свои правила (отвечать голосом,
// каким голосом, кому разрешено спрашивать). Хранится в базе, чтобы
// менять из интерфейса без правки .env и пересоздания контейнера.
type TelegramBotSettings struct {
	// Enabled — принимать вопросы. Выключение не трогает уведомления:
	// тревоги продолжают приходить.
	Enabled bool `json:"enabled"`
	// VoiceReply — отвечать голосовым сообщением, а не текстом.
	VoiceReply bool `json:"voice_reply"`
	// Voice — голос синтеза: спикер русского/английского Silero или
	// Piper-голос (ko/zh), а также random. Пусто — дефолт языка текста
	// у синтезатора (раньше здесь молча стоял aidar для любого языка).
	Voice string `json:"voice"`
	// AllowedChats — дополнительные чаты через запятую. Пусто — разрешён
	// только чат уведомлений: туда система и так пишет, значит получатель
	// доверенный.
	AllowedChats string `json:"allowed_chats"`
	// MaxVoiceSeconds — предел длины вопроса голосом.
	MaxVoiceSeconds int `json:"max_voice_seconds"`
	// HistoryLimit — сколько последних событий показывать модели в сводке.
	HistoryLimit int `json:"history_limit"`
	// SystemPrompt — как отвечать. Пусто — встроенная инструкция.
	//
	// Нужен там, где у объекта своя лексика («проходная», «склад №2»):
	// модель должна называть вещи так же, как их называет охрана.
	SystemPrompt string    `json:"system_prompt"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// DefaultTelegramBotSettings — значения для установки, где бота ещё не
// настраивали.
func DefaultTelegramBotSettings() TelegramBotSettings {
	return TelegramBotSettings{
		Enabled:         true,
		VoiceReply:      true,
		Voice:           "aidar",
		MaxVoiceSeconds: 120,
		HistoryLimit:    8,
	}
}

// Normalize приводит значения к допустимым.
//
// Вызывается и при чтении, и при записи: в базе могло остаться значение
// из старой версии (например, ноль в HistoryLimit), и оно не должно
// превращаться в «показывать модели ноль событий».
func (s *TelegramBotSettings) Normalize() {
	if s.MaxVoiceSeconds <= 0 || s.MaxVoiceSeconds > 600 {
		s.MaxVoiceSeconds = 120
	}
	if s.HistoryLimit <= 0 || s.HistoryLimit > 50 {
		s.HistoryLimit = 8
	}
	// Голоса каталога TTSVoices плюс random; пустой голос не трогаем —
	// синтезатор выберет свой дефолт под язык ответа. Неизвестное
	// значение (остаток старой базы) приводим к русскому дефолту.
	switch s.Voice {
	case "", "aidar", "baya", "kseniya", "xenia", "eugene", "random",
		"en_0", "en_1", "ko_kss", "zh_huayan":
	default:
		s.Voice = "aidar"
	}
}

// UpdateServerSettingsRequest — частичное обновление настроек сервера.
type UpdateServerSettingsRequest struct {
	Storage       *StorageConfig        `json:"storage,omitempty"`
	Snapshots     *StorageConfig        `json:"snapshots,omitempty"`
	Notifications *NotificationSettings `json:"notifications,omitempty"`
	// System — настройки уведомлений о состоянии сервера. Отдельным
	// полем, а не внутри Notifications: у них свои пороги, и страница
	// сохраняет их отдельно от каналов.
	System *SystemConfig `json:"system,omitempty"`
	// Majestic — настройки присмотра за стримером. Отдельным полем,
	// а не внутри System: присмотр не только сообщает, но и действует
	// на камеру, и выключается отдельно от уведомлений о сервере.
	Majestic *MajesticWatchConfig `json:"majestic,omitempty"`
	// Updates — источник обновлений: адрес репозитория, ветка и токен.
	Updates *UpdateSettingsRequest `json:"updates,omitempty"`
}

// CreateCameraRequest — запрос на создание камеры
type CreateCameraRequest struct {
	Name       string `json:"name" validate:"required,min=1,max=255"`
	RTSPUrl    string `json:"rtsp_url"`
	MainStream string `json:"main_stream,omitempty"`
	SubStream  string `json:"sub_stream,omitempty"`
	IP         string `json:"ip,omitempty"`
	MAC        string `json:"mac,omitempty"`
	Firmware   string `json:"firmware,omitempty"`
	// Vendor приходит от сканера: он определяет производителя по API самой
	// камеры, и это самый надёжный источник. Если пусто, сервис попробует
	// определить по прошивке, а не сможет — оставит «неизвестно».
	Vendor   Vendor `json:"vendor,omitempty"`
	SiteID   string `json:"site_id,omitempty"`
	WGIP     string `json:"wg_ip,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	PTZ      bool   `json:"ptz,omitempty"`
	// PTZMode — как управлять поворотом: auto (ONVIF, шаг с переходом на
	// непрерывное), continuous (только непрерывное — для камер вроде V380,
	// не понимающих шаг), off (не управлять).
	PTZMode string `json:"ptz_mode,omitempty"`
	// ChannelNumber — номер канала для внешнего RTSP-доступа (канал 1 → cameras/0).
	ChannelNumber *int `json:"channel_number,omitempty"`
	// Timezone — часовой пояс камеры (IANA). Пусто = пояс сервера.
	Timezone string `json:"timezone,omitempty"`
}

type UpdateCameraRequest struct {
	Name       *string `json:"name,omitempty"`
	RTSPUrl    *string `json:"rtsp_url,omitempty"`
	MainStream *string `json:"main_stream,omitempty"`
	SubStream  *string `json:"sub_stream,omitempty"`
	IP         *string `json:"ip,omitempty"`
	MAC        *string `json:"mac,omitempty"`
	Firmware   *string `json:"firmware,omitempty"`
	// Vendor можно поправить вручную: автоматика определяет производителя
	// по прошивке, а на перешитой камере это может не сработать.
	Vendor   *Vendor `json:"vendor,omitempty"`
	Status   *string `json:"status,omitempty"`
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
	PTZ      *bool   `json:"ptz,omitempty"`
	// PTZMode — auto, continuous или off. nil = не менять.
	PTZMode *string `json:"ptz_mode,omitempty"`
	// Enabled — включить или выключить камеру. Указатель, а не bool:
	// «не передано» и «выключить» — разные вещи, и с обычным bool
	// любое сохранение карточки выключало бы камеру.
	Enabled *bool `json:"enabled,omitempty"`
	// ChannelNumber — номер канала для внешнего RTSP-доступа.
	ChannelNumber *int `json:"channel_number,omitempty"`
	// OSD — оформление наложения на видео. Указатель: nil означает
	// «не менять», иначе сохранение карточки сбрасывало бы настройку.
	OSD *CameraOSD `json:"osd,omitempty"`
	// Timezone — часовой пояс камеры (IANA). nil = не менять, "" = пояс сервера.
	Timezone *string `json:"timezone,omitempty"`
	// StreamRepack — прогонять поток через ffmpeg перед отдачей в go2rtc.
	//
	// Нужно для камер, чей H264 go2rtc не может отдать в браузер напрямую:
	// у V380 (192.168.1.181) поток по RTSP читается, но в WebRTC кадры не
	// собираются (framesReceived = 0) — перепаковка через ffmpeg решает.
	// Цена — процессор на камеру, поэтому по умолчанию выключено.
	StreamRepack *bool `json:"stream_repack,omitempty"`
}

// ScanRequest — запрос на сканирование подсети для поиска камер
type ScanRequest struct {
	Subnet string `json:"subnet" validate:"required"` // "192.168.1.0/24"
	// Subnets — несколько подсетей сразу, через запятую или пробел.
	//
	// Нужно, потому что камеры часто стоят в разных сетях: часть в основной,
	// часть за другим шлюзом или в подсети провайдера. Сканировать их по
	// одной неудобно — приходится ждать окончания каждого скана, чтобы
	// начать следующий.
	//
	// Если поле заполнено, оно используется вместо Subnet; список сетей
	// сканируется последовательно, а результат собирается в один.
	Subnets  []string `json:"subnets,omitempty"`
	Username string   `json:"username"` // для Majestic API
	Password string   `json:"password"`
}

// Типы найденных устройств.
//
// Сканер ищет не только камеры: в сети стоят домофоны, трубки и вызывные
// панели. Раньше они показывались камерами — у трубки Fanvil тот же
// веб-сервер, что у камер Axis, а RTSP нет вовсе. Разделение нужно, чтобы
// интерфейс сразу предложил завести SIP-абонента, а не камеру без потока.
const (
	// DeviceTypeCamera — камера (значение по умолчанию: пустое поле).
	DeviceTypeCamera = "camera"
	// DeviceTypeIntercom — домофон, трубка или вызывная панель.
	DeviceTypeIntercom = "intercom"
	// DeviceTypeRecorder — сетевой видеорегистратор (DVR/NVR/HVR).
	//
	// Заводить его надо не карточкой камеры, а регистратором: у него свои
	// каналы и свой архив, и в сканере это отдельная находка.
	DeviceTypeRecorder = "recorder"
)

// DiscoveredCamera — камера, найденная при сканировании
type DiscoveredCamera struct {
	IP       string `json:"ip"`
	MAC      string `json:"mac,omitempty"`
	Firmware string `json:"firmware,omitempty"`
	Model    string `json:"model,omitempty"`
	Vendor   string `json:"vendor,omitempty"` // openipc, hikvision, dahua, onvif, generic
	// VendorName — название производителя для показа оператору.
	// Отличается от Vendor тем, что это человекочитаемая строка:
	// код нужен для ветвлений, имя — для списка найденных устройств.
	VendorName string `json:"vendor_name,omitempty"`
	// PTZ — у камеры есть ONVIF-служба поворота (ptz_service).
	PTZ bool `json:"ptz,omitempty"`
	// HowFound — код того, как определён производитель: onvif, mac,
	// http_headers, model, majestic, isapi, cgi.
	//
	// Именно код: интерфейс переводится на четыре языка, и русская
	// строка из ответа осталась бы русской для всех. Подпись ставит
	// интерфейс (см. webui/src/pages/ScannerPage.tsx).
	// Это важно для разбора спорных случаев: оператор видит, на чём
	// основан вывод, а не верит вслепую.
	HowFound string `json:"how_found,omitempty"`
	// Source — как устройство попало в список: scan, wsd, mdns, peers.
	//
	// Нужен потому, что пассивные находки (WS-Discovery, mDNS, реестр
	// соседей) появляются без перебора и без учётных данных, и оператору
	// полезно понимать, откуда устройство известно и чему верить. Когда
	// источников несколько, перечисляются через запятую.
	Source     string `json:"source,omitempty"`
	MainStream string `json:"main_stream"`
	SubStream  string `json:"sub_stream"`

	// DeviceType — что это за устройство: camera или intercom (домофон,
	// трубка, вызывная панель).
	//
	// Поле появилось после живой находки: сканер находил трубку Fanvil
	// и показывал её камерой — потому что у неё тот же веб-сервер
	// Rapid Logic, что у камер Axis, а RTSP нет вовсе. Оператор заводил
	// трубку камерой и потом искал, почему у неё нет изображения.
	//
	// Пустое значение означает camera: старые ответы и другие потребители
	// продолжают работать без изменений.
	DeviceType string `json:"device_type,omitempty"`
	// SipKind — вид абонента SIP для найденного домофона (panel, camera,
	// monitor, softphone). Нужен, чтобы интерфейс сразу предложил завести
	// учётную запись правильного вида: вид определяет драйвер Asterisk,
	// а от драйвера зависит, будет ли устройство звонить вообще.
	SipKind string `json:"sip_kind,omitempty"`
	// Serial — серийный номер устройства, если оно себя назвало (у
	// регистраторов XM он приходит в ответе службы обнаружения).
	Serial string `json:"serial,omitempty"`
	// Channels — сколько видеоканалов у устройства. Заполняется у
	// регистраторов: по нему видно, сколько камер на нём всего.
	Channels int    `json:"channels,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	Username string `json:"username,omitempty"` // учётные данные, которые подошли
	Password string `json:"password,omitempty"`
	Online   bool   `json:"online"`
	// AlreadyAdded — этот адрес уже заведён в системе. Повторное
	// добавление создаст дубль и второй путь в медиасервере, поэтому
	// такие устройства помечаем, а не показываем как новые.
	AlreadyAdded bool `json:"already_added"`
	// AddedID — идентификатор уже заведённой камеры, чтобы из сканера
	// можно было перейти в её карточку.
	AddedID string `json:"added_id,omitempty"`
}

// ScanResult — результат сканирования подсети
type ScanResult struct {
	Subnet  string             `json:"subnet"`
	Total   int                `json:"total"` // всего просканировано IP
	Found   int                `json:"found"` // найдено камер
	Added   int                `json:"added"` // из них уже заведено в системе
	Cameras []DiscoveredCamera `json:"cameras"`
	// Reachable — отвечает ли подсеть с нашего сервера вообще.
	//
	// Нужен, когда подсеть чужая: сканер умеет работать с любой сетью,
	// но дойти до неё можно только при наличии маршрута. Раньше в таком
	// случае возвращался пустой список без объяснения, и отличить
	// «камер нет» от «сеть недоступна» было невозможно — оператор
	// проверял настройки камер, а дело было в маршрутизации.
	Reachable bool `json:"reachable"`
	// Notes — объяснения, когда камер не нашлось, но сеть должна была быть.
	//
	// Код и подстановки вместо готового текста: причин несколько
	// (нет маршрута, не отвечает ни один адрес, ошибка одной из
	// нескольких подсетей), и текст каждой должен быть на языке
	// оператора. Для случаев, где понятной подписи не сложить, есть
	// Detail — техническая подробность.
	Notes []ScanNote `json:"notes,omitempty"`
}

// ScanNote — пояснение к результату сканирования.
type ScanNote struct {
	Code   string            `json:"code"`
	Params map[string]string `json:"params,omitempty"`
	Detail string            `json:"detail,omitempty"`
}

type CreateACSControllerRequest struct {
	Name     string `json:"name" validate:"required"`
	Vendor   string `json:"vendor" validate:"required,oneof=hikvision dahua promwad skud z5r beward"`
	IP       string `json:"ip" validate:"required,ip"`
	Port     int    `json:"port" validate:"min=1,max=65535"`
	Login    string `json:"login"`
	Password string `json:"password"`
	SiteID   string `json:"site_id,omitempty"`
}

type LoginRequest struct {
	Username string `json:"username" validate:"required"`
	Password string `json:"password" validate:"required"`
	// Client — из какого интерфейса входят: web или app. Пусто — веб:
	// скрипты и настольные клиенты метку не шлют.
	Client string `json:"client"`
}

// UpdateACSControllerRequest — изменение параметров контроллера СКУД.
//
// Vendor не меняется: он определяет протокол общения, и смена вендора
// означала бы другое устройство, а не правку его адреса.
type UpdateACSControllerRequest struct {
	Name     string `json:"name" validate:"required"`
	IP       string `json:"ip" validate:"required,ip"`
	Port     int    `json:"port" validate:"min=1,max=65535"`
	Login    string `json:"login"`
	Password string `json:"password"`
	SiteID   string `json:"site_id,omitempty"`

	// CameraID — UUID камеры. Пустая строка отвязывает камеру.
	CameraID string `json:"camera_id"`
	// CaptureMode: off, snapshot, clip.
	CaptureMode string `json:"capture_mode"`
	// CaptureEvents — список событий доступа для съёмки.
	CaptureEvents []string `json:"capture_events"`
	ClipSeconds   int      `json:"clip_seconds"`
}

// AddACSCardRequest — заведение карты доступа.
//
// Диапазоны полей шире Wiegand-26: контроллеры Z5R работают с шестибайтовым
// кодом, где facility занимает 16 бит, а номер карты — 32 бита. Ограничение
// проверяется ещё и в адаптере контроллера: у разных вендоров пределы свои,
// и отказ должен приходить от того устройства, которому карта адресована.
type AddACSCardRequest struct {
	ControllerID string `json:"controller_id" validate:"required,uuid"`
	Facility     int    `json:"facility" validate:"min=0,max=65535"`
	// Card — int64: 32-битный номер не вмещается в int на 32-битной платформе.
	Card   int64  `json:"card" validate:"min=0"`
	Name   string `json:"name"`
	Group  string `json:"group"`
	Access int    `json:"access" validate:"min=0,max=1"`
	Active *bool  `json:"active,omitempty"`

	// Position — должность владельца карты.
	Position string `json:"position"`
	// AccessLevel — уровень доступа; смысл задаёт оператор.
	AccessLevel int `json:"access_level" validate:"min=0"`

	// KeyType — назначение ключа: простой, мастер или блокирующий.
	//
	// Пустое значение считается обычным пропуском: поле появилось позже
	// самих карт, и требовать его от старых клиентов нельзя.
	KeyType KeyType `json:"key_type" validate:"omitempty,oneof=simple master blocking"`
}

type LoginResponse struct {
	Token string `json:"token"`
	// RefreshToken — долгоживущий токен только для продления сессии.
	//
	// Зачем отдельно: рабочий токен живёт сутки и на этом сроке истекает
	// посреди работы — оператор видел «нужно войти заново» и терял
	// открытый архив. Продление отдельным токеном даёт клиенту возможность
	// молча получить новый рабочий токен, а серверу — короткий срок жизни
	// основного: украденный рабочий токен бесполезен через сутки.
	//
	// Пустое поле у старых сборок клиентов означает «продления нет».
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at"`
	User         User   `json:"user"`
}

type OpenDoorRequest struct {
	DoorID string `json:"door_id" validate:"required"`
}

// IngestACSEventRequest — событие, которое контроллер СКУД сам присылает
// на сервер (push-канал). Поля соответствуют тому, что отдаёт прошивка
// контроллера: facility+card_number образуют код Wiegand, flags — битовую
// маску (например, «дверь открыта по карте» или «дверь взломана»).
//
// ControllerID в запросе нет намеренно: контроллер не знает своего UUID
// в базе, сервер сопоставляет его по IP отправителя.
type IngestACSEventRequest struct {
	DeviceID   string         `json:"device_id"`
	EventType  string         `json:"event_type"`
	Facility   int            `json:"facility"`
	CardNumber string         `json:"card_number"`
	Name       string         `json:"name"`
	DoorID     string         `json:"door_id"`
	Timestamp  int64          `json:"timestamp"`
	Flags      int            `json:"flags"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// PaginatedEventResponse — пагинированный список событий
type PaginatedEvents struct {
	Events   []DetectionEvent `json:"events"`
	Total    int64            `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
	// Captions — состояние очереди описаний кадров. Подпись считается уже
	// после события, и когда модель занята, её нет: интерфейс по этим
	// числам объясняет оператору, что описания появятся позже, а не что
	// поиск сломался.
	Captions *CaptionQueueStatus `json:"captions,omitempty"`
}

// CaptionQueueStatus — состояние очереди подписей событий.
type CaptionQueueStatus struct {
	// Queued — сколько заданий ждёт обработки.
	Queued int `json:"queued"`
	// Dropped — отброшено из-за переполнения очереди.
	Dropped int64 `json:"dropped"`
	// Stale — пропущено как устаревшие (модель не успевала).
	Stale int64 `json:"stale"`
	// LastMs — сколько заняла последняя удачная подпись, мс.
	LastMs int64 `json:"last_ms"`
	// Cooling — модель на паузе после серии неудач.
	Cooling bool `json:"cooling"`
}

type PaginatedRecordings struct {
	Recordings []Recording `json:"recordings"`
	Total      int64       `json:"total"`
	Page       int         `json:"page"`
	PageSize   int         `json:"page_size"`
}

// Stats — статистика системы
type Stats struct {
	TotalCameras   int     `json:"total_cameras"`
	OnlineCameras  int     `json:"online_cameras"`
	TotalEvents24h int64   `json:"total_events_24h"`
	DiskUsedGB     float64 `json:"disk_used_gb"`
	DiskTotalGB    float64 `json:"disk_total_gb"`
	ACSOnline      int     `json:"acs_online"`
	ACSTotal       int     `json:"acs_total"`
	// DisabledCameras — камеры, выключенные вручную. Отдельно от online и
	// от общего числа: выключенная камера не «пропала», и в отчёте о
	// неисправностях её быть не должно.
	DisabledCameras int `json:"disabled_cameras"`

	// Показатели сервера. Считаются по разнице двух замеров, поэтому
	// при первом запросе после запуска загрузка процессора и скорость
	// сети приходят нулевыми — интервал усреднения ещё не набран.
	CPUUsagePercent float64 `json:"cpu_usage_percent"`
	CPUCores        int     `json:"cpu_cores"`
	Load1           float64 `json:"load1"`
	Load5           float64 `json:"load5"`
	Load15          float64 `json:"load15"`
	MemTotalMB      float64 `json:"mem_total_mb"`
	MemUsedMB       float64 `json:"mem_used_mb"`
	MemUsedPercent  float64 `json:"mem_used_percent"`
	UptimeSec       int64   `json:"uptime_sec"`

	// Сеть: активный интерфейс, скорость линка и текущий трафик.
	//
	// Интерфейс определяется по маршруту по умолчанию, а не по списку
	// известных имён: в другой установке адаптер называется иначе.
	NetInterface     string  `json:"net_interface"`
	NetLinkSpeedMbps float64 `json:"net_link_speed_mbps"`
	NetUp            bool    `json:"net_up"`
	NetRxMbps        float64 `json:"net_rx_mbps"`
	NetTxMbps        float64 `json:"net_tx_mbps"`
	NetRxTotalGB     float64 `json:"net_rx_total_gb"`
	NetTxTotalGB     float64 `json:"net_tx_total_gb"`
	NetRxErrors      uint64  `json:"net_rx_errors"`
	NetTxErrors      uint64  `json:"net_tx_errors"`

	// Видеокарты и датчики температуры приходят со службы на хосте: в
	// контейнере ни карты, ни датчиков не видно. Пустой список означает,
	// что данных нет, а не что карта не загружена.
	GPUs    []GPUStat `json:"gpus"`
	CPUTemp *float64  `json:"cpu_temp"`

	// Домофония: сколько абонентов заведено и сколько на связи. Число
	// онлайн берётся у Asterisk, а не из нашего журнала: регистрация —
	// факт состояния SIP, а не событие нашей базы.
	SIPTotal  int `json:"sip_total"`
	SIPOnline int `json:"sip_online"`

	// Хранилище архива и снимков — по записи на каждый вид данных.
	//
	// Отдельные записи, а не одна общая цифра: пути настраиваются раздельно
	// и в другой установке лежат на разных дисках. «Свободно 40 ГБ» на
	// общем счётчике тогда означало бы не то место, куда пишется архив.
	Storage []StorageStat `json:"storage"`
}

// StorageStat — состояние хранилища одного вида данных: архив записей или
// снимки событий.
//
// TotalGB/UsedGB/FreeGB описывают раздел целиком (его видно и другим
// программам на этой машине), а DataGB/Files — только наши файлы в
// настроенном каталоге. Разница важна: занятое место на диске может быть
// чужим, и по нему нельзя судить, сколько занимает архив.
type StorageStat struct {
	// Kind — вид данных: "recordings" или "snapshots".
	Kind string `json:"kind"`
	// Backend — куда пишем: "local" (диск) или "minio" (S3).
	Backend string `json:"backend"`
	// Path — каталог локального хранилища. Для S3 пустой.
	Path string `json:"path"`
	// Exists — каталог существует и доступен. Ложное значение при
	// локальном хранилище означает, что архив сейчас некуда писать, и это
	// важнее любых цифр.
	Exists        bool    `json:"exists"`
	TotalGB       float64 `json:"total_gb"`
	UsedGB        float64 `json:"used_gb"`
	FreeGB        float64 `json:"free_gb"`
	UsedPercent   float64 `json:"used_percent"`
	DataGB        float64 `json:"data_gb"`
	Files         int64   `json:"files"`
	RetentionDays int     `json:"retention_days"`
	// Online — доступно ли внешнее хранилище прямо сейчас. Указатель, потому
	// что три состояния различаются по смыслу: nil — проверка не выполнялась
	// (локальный диск), true — доступно, false — не отвечает. Без этого
	// оператор видел пустой архив и не знал, чья это вина.
	Online *bool `json:"online,omitempty"`
	// Endpoint — адрес внешнего хранилища, чтобы в интерфейсе было видно,
	// куда именно пишется архив: на стенде с двумя серверами это первое, что
	// нужно проверить.
	Endpoint string `json:"endpoint,omitempty"`
	// Error — почему цифры не получены. Пустое значение означает успех.
	Error string `json:"error,omitempty"`
}

// GPUStat — состояние одной видеокарты для панели показателей.
//
// Числовые поля — указатели: nvidia-smi отдаёт «N/A» там, где датчика
// нет, и ноль загрузки нужно отличать от отсутствия данных.
type GPUStat struct {
	Name          string   `json:"name"`
	Utilization   *float64 `json:"utilization"`
	MemoryUsedMB  *float64 `json:"memory_used_mb"`
	MemoryTotalMB *float64 `json:"memory_total_mb"`
	Temperature   *float64 `json:"temperature"`
}

// VisitorPoint — один интервал в подсчёте посетителей.
//
// Разделение на вход и выход, а не одно число: по разнице видно, ушёл ли
// человек, который вошёл, а по сумме нельзя этого понять вовсе. Направление
// приходит от детектора: он сравнивает, с какой стороны линии был объект в
// прошлом кадре и с какой — в текущем.
type VisitorPoint struct {
	// At — начало интервала (час или сутки) в часовом поясе сервера.
	//
	// Строка, а не time.Time: значение приходит из SQL уже приведённым к поясу
	// сервера, и если отдать его как метку времени, сериализация добавит «Z» —
	// браузер прочитает это как UTC и покажет время со сдвигом.
	At      string `json:"at"`
	Entered int    `json:"entered"`
	Exited  int    `json:"exited"`
}

// VisitorCameraStat — счётчик одной камеры за период.
//
// EnabledLine говорит, настроена ли на камере линия: ноль у камеры без линии
// означает «нечего считать», а не «никто не проходил». Без этого признака
// оператор искал бы поломку там, где просто не включён подсчёт.
type VisitorCameraStat struct {
	CameraID    uuid.UUID `json:"camera_id"`
	CameraName  string    `json:"camera_name"`
	Status      string    `json:"status"`
	Enabled     bool      `json:"enabled"`
	EnabledLine bool      `json:"enabled_line"`
	// LineDirection — что камера считает: both, forward (только вход) или
	// backward (только выход). Без этого признака ноль в одной из колонок
	// выглядит одинаково и при «не считаем», и при «никто не проходил».
	LineDirection string `json:"line_direction"`
	Entered       int    `json:"entered"`
	Exited        int    `json:"exited"`
}
