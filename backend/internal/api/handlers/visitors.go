package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// parseUUID разбирает UUID из параметра запроса.
func parseUUID(raw string) (uuid.UUID, error) {
	return uuid.Parse(strings.TrimSpace(raw))
}

// intersectCameraIDs сужает список доступных камер одной выбранной.
//
// Возвращает:
//   - nil, если доступны все камеры (allowed == nil) — выбранная тоже;
//   - пустой срез, если камера недоступна: обработчик ответит 404;
//   - срез с одним id, если камера есть в списке доступных.
//
// Отдельная функция, а не проверка «на месте»: разница между «доступны все» и
// «доступна одна» легко теряется в условии внутри обработчика, и ошибка здесь
// означала бы чужие данные в ответе.
func intersectCameraIDs(allowed []uuid.UUID, id uuid.UUID) []uuid.UUID {
	if allowed == nil {
		return []uuid.UUID{id}
	}
	for _, a := range allowed {
		if a == id {
			return []uuid.UUID{id}
		}
	}
	return []uuid.UUID{}
}

// visitorDefaultHours — период по умолчанию для подсчёта посетителей.
//
// Сутки, а не час: счётчик нужен для ответа «сколько людей прошло за день», и
// с часовым периодом его пришлось бы выставлять каждый раз вручную.
const visitorDefaultHours = 24

// visitorMaxHours — предел периода. Ограничение не техническое, а смысловое:
// за больший срок строятся графики, а не счётчики, и запрос по месяцам одним
// куском нагружает базу без пользы.
const visitorMaxHours = 24 * 90

// visitorHours разбирает параметр hours, приводя его к допустимому диапазону.
func visitorHours(r *http.Request) int {
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if hours < 1 || hours > visitorMaxHours {
		return visitorDefaultHours
	}
	return hours
}

// visitorClass разбирает фильтр по классу объекта.
//
// По умолчанию person. Явное `class=all` снимает фильтр: на линии у проезжей
// части оператор может считать машины, и запрещать это незачем.
func visitorClass(r *http.Request) string {
	switch strings.TrimSpace(r.URL.Query().Get("class")) {
	case "", "person":
		return "person"
	case "all":
		return ""
	default:
		return strings.TrimSpace(r.URL.Query().Get("class"))
	}
}

// Visitors отдаёт подсчёт посетителей по интервалам.
//
// Параметры: hours (период), group (hour|day), camera_id (одна камера),
// class (person по умолчанию, all — без фильтра).
//
// Права проверяются тем же guard, что и у журнала событий: число проходов по
// скрытой камере — такая же информация о людях, как и сами события.
func (h *EventHandler) Visitors(w http.ResponseWriter, r *http.Request) {
	hours := visitorHours(r)
	group := strings.TrimSpace(r.URL.Query().Get("group"))
	if group == "" {
		// До суток логичнее часы, дальше — дни: 720 точек на графике не нужны.
		group = "hour"
		if hours > 48 {
			group = "day"
		}
	}

	allowed := allowedCameraFilter(r, h.guard)
	// Явно выбранная камера сужает выборку, но не расширяет её: guard уже
	// вернул список доступных, и фильтр пересекается с ним.
	if raw := strings.TrimSpace(r.URL.Query().Get("camera_id")); raw != "" {
		id, err := parseUUID(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "camera_id — это UUID"})
			return
		}
		allowed = intersectCameraIDs(allowed, id)
		if len(allowed) == 0 {
			// Камера недоступна — отвечаем как за несуществующую, чтобы по
			// разнице кодов нельзя было выяснить, что она есть.
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
			return
		}
	}

	until := time.Now()
	since := until.Add(-time.Duration(hours) * time.Hour)

	points, err := h.svc.VisitorStats(r.Context(), allowed, since, until,
		group, localZoneName(), visitorClass(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var entered, exited int
	for _, p := range points {
		entered += p.Entered
		exited += p.Exited
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"hours":   hours,
		"group":   group,
		"from":    since,
		"to":      until,
		"entered": entered,
		"exited":  exited,
		"total":   entered + exited,
		"points":  points,
	})
}

// VisitorsSummary отдаёт сводку по камерам: сколько прошло через каждую.
//
// Отдельный ответ, а не тот же список с группировкой в браузере: сводка нужна
// на экране, где иначе пришлось бы сложить десятки рядов на клиенте, и каждое
// обновление гоняло бы все точки заново.
func (h *EventHandler) VisitorsSummary(w http.ResponseWriter, r *http.Request) {
	hours := visitorHours(r)

	allowed := allowedCameraFilter(r, h.guard)

	until := time.Now()
	since := until.Add(-time.Duration(hours) * time.Hour)

	cameras, err := h.svc.VisitorsByCamera(r.Context(), allowed, since, until, visitorClass(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var entered, exited int
	for _, c := range cameras {
		entered += c.Entered
		exited += c.Exited
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"hours":   hours,
		"from":    since,
		"to":      until,
		"entered": entered,
		"exited":  exited,
		"total":   entered + exited,
		"cameras": cameras,
	})
}
