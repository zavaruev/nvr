// Package cameraevents принимает события детекции от самих камер.
//
// Зачем отдельный слой. У части камер есть бортовой детектор: NPU считает
// людей и машины прямо на устройстве, а Hikvision умеет Smart-события
// (пересечение линии, вторжение в область). Эти события приходят быстрее
// и дешевле, чем наш анализ кадров, но говорят на разных языках: ONVIF,
// фирменный ISAPI, WebSocket OpenIPC. Здесь они приводятся к одному виду
// и публикуются в NATS тем же сообщением, что и наш ai-detector. Дальше
// работают уже существующие подписчики: база, снимки, запись, уведомления,
// вебхуки и поток событий для операторов.
package cameraevents

import (
	"context"
	"time"

	"github.com/nvr/backend/internal/domain"
	"github.com/rs/zerolog/log"
)

// Event — нормализованное событие камеры.
//
// Поля совпадают с сообщением ai-detector (internal/nats.DetectionEvent),
// поэтому подписчик не различает, кто нашёл объект. Source и Native
// остаются в metadata: по ним видно происхождение события, но фильтры
// и уведомления работают одинаково.
type Event struct {
	CameraID    string             `json:"camera_id"`
	Timestamp   float64            `json:"timestamp"`
	ObjectClass string             `json:"object_class"`
	Confidence  float64            `json:"confidence"`
	BBox        map[string]float64 `json:"bbox,omitempty"`
	Metadata    map[string]any     `json:"metadata,omitempty"`
	// RecognizePlate — прочитанный камерой номер.
	//
	// Камера отдаёт только текст: ни картинки номера, ни уверенности в
	// нашем формате. Текст идёт тем же полем, что присылает наш OCR, —
	// подписчик дальше не различает, кто прочитал номер.
	RecognizePlate *PlateProbe `json:"recognize_plate,omitempty"`
	// SnapshotJPEG — кадр события в base64, снятый с камеры в момент
	// чтения. Нужен, чтобы событие было с картинкой: сама камера по
	// WebSocket её не присылает.
	SnapshotJPEG string `json:"snapshot_jpeg,omitempty"`
}

// PlateProbe — результат чтения номера.
type PlateProbe struct {
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
}

// Publisher — шина, в которую уходят события.
//
// Интерфейс, а не конкретное подключение к NATS: менеджер проверяется
// тестами без брокера, а способ доставки можно заменить, не трогая
// разбор протоколов камер.
type Publisher interface {
	Publish(subject string, data []byte) error
}

// Source — один протокол получения событий с камеры.
type Source interface {
	// Name — короткое имя источника для журнала и metadata.
	Name() string
	// Run работает до отмены ctx или до обрыва связи. Обрыв возвращается
	// ошибкой: переподключение и задержку делает менеджер, один раз для
	// всех источников.
	Run(ctx context.Context, emit func(Event) error) error
}

// credentials достаёт логин и пароль камеры из settings.
func credentials(settings map[string]any) (string, string) {
	var user, pass string
	if settings == nil {
		return user, pass
	}
	if v, ok := settings["username"].(string); ok {
		user = v
	}
	if v, ok := settings["password"].(string); ok {
		pass = v
	}
	return user, pass
}

// eventTime переводит время события в unix-секунды с долями.
//
// Детектор присылает именно такой формат, и подписчик разбирает его
// одинаково для всех источников. Нулевое время означает «сейчас»: часть
// камер не сообщает время в событии, и подставлять 1970 год нельзя.
func eventTime(t time.Time) float64 {
	if t.IsZero() {
		t = time.Now()
	}
	return float64(t.UnixNano()) / 1e9
}

// Допустимое расхождение часов камеры с нашими.
//
// В прошлое — неделя: столько событие может пролежать на камере, пока
// связь с ней не восстановится. В будущее — час: небольшая поправка часов
// допустима, но дальше событие уже встаёт в журнале впереди настоящих.
const (
	cameraClockBackSkew   = 7 * 24 * time.Hour
	cameraClockFutureSkew = time.Hour
)

// cameraClockMin — нижняя граница разумной даты: камера без NTP после
// сброса часов показывает 1970 год, и событие уезжает в самое начало
// журнала, где его тоже никто не ищет.
var cameraClockMin = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// cameraTimeOrNow возвращает время события по часам камеры, если этому
// времени можно верить, и подменяет его моментом приёма, если нельзя.
//
// Камеры сообщают время своих событий сами (ONVIF UtcTime, Hikvision
// dateTime, OpenIPC agreedReads[].t), но часы у них без NTP сбиты, а
// прошивка может прислать и вовсе мусор: 16.12.2026 пришло чтение номера с
// датой 27.03.2223 — и событие оказалось в конце шкалы архива, найти его
// оператор уже не мог. Поэтому неправдоподобное время заменяем нашим:
// неточная дата лучше, чем дата, которой не бывает.
//
// now передаётся аргументом, чтобы правило проверялось тестом без
// привязки к текущему времени.
func cameraTimeOrNow(cameraTime, now time.Time) time.Time {
	if cameraTime.IsZero() {
		return now
	}
	if cameraTime.Before(cameraClockMin) ||
		cameraTime.Before(now.Add(-cameraClockBackSkew)) ||
		cameraTime.After(now.Add(cameraClockFutureSkew)) {
		log.Warn().Time("camera_time", cameraTime).Time("now", now).
			Msg("камерные события: время из камеры неправдоподобно, ставим момент приёма")
		return now
	}
	return cameraTime
}

// settingsFor — настройки приёма событий конкретной камеры.
func settingsFor(cam domain.Camera) domain.CameraEventsSettings {
	return domain.CameraEventsFromSettings(cam.Settings)
}
