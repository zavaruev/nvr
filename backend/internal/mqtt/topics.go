package mqtt

import "strings"

// Topics собирает имена тем. Один тип вместо склейки строк по месту: имена
// тем — публичный контракт, и опечатка в одном из десяти мест ломает
// автоматизацию молча.
type Topics struct {
	prefix string
}

func NewTopics(prefix string) Topics {
	if prefix == "" {
		prefix = DefaultTopicPrefix
	}
	return Topics{prefix: strings.Trim(prefix, "/")}
}

// Root возвращает префикс всех тем.
func (t Topics) Root() string { return t.prefix }

func (t Topics) path(parts ...string) string {
	return t.prefix + "/" + strings.Join(parts, "/")
}

// Available — состояние шины: online, stopped или offline (Will).
func (t Topics) Available() string { return t.path("available") }

// Events — журнал событий объектов в формате Frigate.
func (t Topics) Events() string { return t.path("events") }

// TrackedObjectUpdate — обновления уже известного события: подпись,
// лицо, номер.
func (t Topics) TrackedObjectUpdate() string { return t.path("tracked_object_update") }

// Reviews — журнал review-элементов в формате Frigate.
func (t Topics) Reviews() string { return t.path("reviews") }

// Stats — периодическая статистика сервера.
func (t Topics) Stats() string { return t.path("stats") }

// CameraActivity — сведения о камерах по запросу onConnect.
func (t Topics) CameraActivity() string { return t.path("camera_activity") }

// OnConnect — команда «опубликуй camera_activity».
func (t Topics) OnConnect() string { return t.path("onConnect") }

// Access — события СКУД: тема NVR, аналога у Frigate нет.
func (t Topics) Access() string { return t.path("access") }

// SecurityMode — текущий режим охраны (retained).
//
// Retained намеренно: Home Assistant и чужие системы подписываются в любой
// момент и должны сразу узнать режим, а не ждать следующего переключения.
func (t Topics) SecurityMode() string { return t.path("security", "mode") }

// SecurityAlarm — тревога: событие в охраняемой зоне.
func (t Topics) SecurityAlarm() string { return t.path("security", "alarm") }

// SecurityTrigger — приём внешних сигналов (gate_open и подобные).
func (t Topics) SecurityTrigger(source string) string {
	return t.path("trigger", source)
}

// Camera — корень тем камеры.
func (t Topics) Camera(slug string) string { return t.path(slug) }

// Object — счётчик объектов класса.
func (t Topics) Object(slug, class string) string { return t.path(slug, class) }

// ObjectActive — счётчик активных объектов класса.
func (t Topics) ObjectActive(slug, class string) string { return t.path(slug, class, "active") }

// ObjectSnapshot — JPEG последнего объекта класса.
func (t Topics) ObjectSnapshot(slug, class string) string {
	return t.path(slug, class, "snapshot")
}

// AudioType — ON/OFF звукового события класса.
func (t Topics) AudioType(slug, class string) string { return t.path(slug, "audio", class) }

// AudioDBFS — громкость последнего звукового события.
func (t Topics) AudioDBFS(slug string) string { return t.path(slug, "audio", "dBFS") }

// Status — состояние роли камеры: detect, record, audio.
func (t Topics) Status(slug, role string) string { return t.path(slug, "status", role) }

// ToggleState и ToggleSet — состояние и команда переключателя.
func (t Topics) ToggleState(slug, feature string) string { return t.path(slug, feature, "state") }
func (t Topics) ToggleSet(slug, feature string) string   { return t.path(slug, feature, "set") }

// PTZ — команды поворотной камеры.
func (t Topics) PTZ(slug string) string { return t.path(slug, "ptz") }

// Motion — индикатор движения камеры (без /state: отдельный топик,
// как у Frigate).
func (t Topics) Motion(slug string) string { return t.path(slug, "motion") }

// PTZTrackActive — идёт ли слежение за целью прямо сейчас.
func (t Topics) PTZTrackActive(slug string) string {
	return t.path(slug, "ptz_autotracker", "active")
}
