package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

type EventHandler struct {
	svc *service.EventService
	// guard — что видно тому, кто пришёл: события показываются только по
	// разрешённым камерам.
	guard *AccessGuard
	// storage нужен, чтобы при удалении события убрать его снимок из
	// хранилища. Может быть nil (без хранилища) — тогда остаётся только
	// запись в базе.
	storage *service.StorageService
	// captions — состояние очереди подписей, если подписи включены.
	// nil означает «подписи выключены» — поле в ответе не появится.
	captions func() domain.CaptionQueueStatus
}

// WithStorage подключает хранилище файлов — для удаления снимков событий.
func (h *EventHandler) WithStorage(st *service.StorageService) *EventHandler {
	h.storage = st
	return h
}

// WithCaptions подключает источник состояния очереди подписей.
func (h *EventHandler) WithCaptions(fn func() domain.CaptionQueueStatus) *EventHandler {
	h.captions = fn
	return h
}

func NewEventHandler(svc *service.EventService) *EventHandler {
	return &EventHandler{svc: svc}
}

// WithGuard подключает проверку доступа к камерам.
func (h *EventHandler) WithGuard(guard *AccessGuard) *EventHandler {
	h.guard = guard
	return h
}

func (h *EventHandler) List(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	cameraIDStr := r.URL.Query().Get("camera_id")
	var cameraID *uuid.UUID
	if cameraIDStr != "" {
		id, err := uuid.Parse(cameraIDStr)
		if err == nil {
			cameraID = &id
		}
	}

	events, total, err := h.svc.List(r.Context(), cameraID, allowedCameraFilter(r, h.guard),
		r.URL.Query().Get("object_class"),
		parseTimeParam(r, "from"), parseTimeParam(r, "to"),
		strings.TrimSpace(r.URL.Query().Get("search")),
		// Тип события: object, line, face, plate. Пустое значение — все типы.
		strings.TrimSpace(r.URL.Query().Get("kind")), page, pageSize)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	resp := domain.PaginatedEvents{
		Events:   events,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}
	if h.captions != nil {
		status := h.captions()
		resp.Captions = &status
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseTimeParam читает время из параметра запроса.
//
// Принимаем формат RFC3339 (его отдаёт браузер через toISOString) и секунды
// Unix — второй удобно писать руками при проверке через curl.
func parseTimeParam(r *http.Request, name string) *time.Time {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return &t
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
		t := time.Unix(sec, 0)
		return &t
	}
	return nil
}

func (h *EventHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	event, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}

	// Событие скрытой камеры отвечает тем же «не найдено», что и
	// несуществующее: по разнице ответов можно перечислить парк.
	if !h.guard.Allows(r, event.CameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}

	writeJSON(w, http.StatusOK, event)
}

// SetProtected ставит или снимает защиту события от удаления.
//
// Тело запроса: {"protected": true|false}. Защищённое событие не трогает
// ни очистка по сроку хранения, ни ручное удаление — оператору нужно
// сохранить отдельный кадр (происшествие, номер), не отключая очистку.
func (h *EventHandler) SetProtected(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	// Указатель, а не bool: отсутствие поля в теле — ошибка запроса, а не
	// «снять защиту». Иначе опечатка в имени поля молча снимала бы её.
	var req struct {
		Protected *bool `json:"protected"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Protected == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "protected: true|false is required"})
		return
	}

	event, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}
	// Событие скрытой камеры отвечает так же, как несуществующее: иначе по
	// ответу можно было бы перечислить чужие камеры.
	if !h.guard.Allows(r, event.CameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}

	found, err := h.svc.SetProtected(r.Context(), id, *req.Protected)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":        id,
		"protected": *req.Protected,
	})
}

// Delete удаляет событие из журнала вместе со снимком в хранилище.
//
// Защищённое событие не удаляется (409): интерфейс должен отличить запрет
// от «уже нет», а не показать «удалено», ничего не удалив.
func (h *EventHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	event, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}
	if !h.guard.Allows(r, event.CameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}
	if event.Protected {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "event is protected"})
		return
	}

	found, err := h.svc.Delete(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}

	// Файлы убираем после удаления строки: без неё в базе снимок уже не
	// найдёт очистка. Если хранилище недоступно, событие всё равно удалено —
	// оставшийся объект менее неприятен, чем ошибка на экране при удачном
	// удалении.
	if h.storage != nil {
		for _, p := range []string{event.SnapshotPath, event.ThumbnailPath} {
			if p == "" {
				continue
			}
			if err := h.storage.DeleteStoredFile(r.Context(), p); err != nil {
				log.Warn().Err(err).Str("path", p).
					Msg("событие удалено, но файл снимка удалить не удалось")
			}
		}
	}

	writeJSON(w, http.StatusNoContent, nil)
}

// CrossingStats отдаёт счётчик пересечений линии по камере.
//
// Период задаётся часами (hours), по умолчанию сутки: счётчик нужен, чтобы
// видеть работу линии, не разбирая список событий.
func (h *EventHandler) CrossingStats(w http.ResponseWriter, r *http.Request) {
	cameraID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if hours < 1 || hours > 24*30 {
		hours = 24
	}

	// Счётчик относится к камере, а не к событиям вообще: показывать число
	// пересечений линии на скрытой камере нельзя.
	if !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}

	since := time.Now().Add(-time.Duration(hours) * time.Hour)

	forward, backward, err := h.svc.CrossingStats(r.Context(), cameraID, since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"hours":    hours,
		"forward":  forward,
		"backward": backward,
		"total":    forward + backward,
	})
}
