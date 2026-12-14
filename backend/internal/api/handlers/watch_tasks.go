package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/watcher"
)

// WatchTaskHandler — задачи наблюдения: адресные подписки на события.
//
// Отличается от сохранённых поисков по архиву тем, что у задачи есть
// получатель. Поэтому создание идёт от имени пользователя, а список
// показывает, кто её завёл.
type WatchTaskHandler struct {
	svc *watcher.Service
}

// NewWatchTaskHandler создаёт обработчик.
func NewWatchTaskHandler(svc *watcher.Service) *WatchTaskHandler {
	return &WatchTaskHandler{svc: svc}
}

// List отдаёт задачи наблюдения текущего пользователя.
//
// Фильтр по адресату обязателен: подписка — это личное, и чужой человек не
// должен видеть, за кем следит коллега. Задачи из Telegram (channel
// telegram, target = chat_id) в приложении не показываются: связать чат с
// учётной записью нечем, а отдавать их всем было бы утечкой.
func (h *WatchTaskHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "наблюдение не настроено"})
		return
	}

	var (
		items []watcher.Task
		err   error
	)
	if user := middleware.UserFromContext(r.Context()); user != nil {
		items, err = h.svc.ListForOwner(r.Context(), user.ID)
	} else {
		// Без учётной записи (служебный клиент) отдаём всё: это внутренний
		// доступ, а не пользовательский экран.
		items, err = h.svc.List(r.Context())
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось прочитать задачи"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": items})
}

// Create сохраняет задачу.
//
// Критерии приходят уже разобранными: разбор фразы — отдельный слой
// (бот и ассистент), а здесь только запись и проверка.
func (h *WatchTaskHandler) Create(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "наблюдение не настроено"})
		return
	}

	var input watcher.Input
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
		return
	}
	if strings.TrimSpace(input.Title) == "" && strings.TrimSpace(input.SourceText) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужен заголовок или фраза задачи"})
		return
	}

	// Автор — из токена: задача адресная, и в списке должно быть видно,
	// чья она. Без автора запись допустима (создана сервером), но из
	// интерфейса это всегда вошедший пользователь.
	var createdBy uuid.UUID
	if user := middleware.UserFromContext(r.Context()); user != nil {
		createdBy = user.ID
	}

	// Адресат push всегда владелец токена: иначе приложение могло бы
	// подписать другого человека на события, к которым тот не имеет
	// отношения. Сервер подставляет получателя сам.
	//
	// У задачи может быть несколько каналов сразу, поэтому «push» ищем в
	// списке: в этом случае получатель тоже задаётся сервером, а Telegram и
	// MAX берут чат из общих настроек уведомлений.
	wantsPush := strings.EqualFold(strings.TrimSpace(input.Channel), "push")
	for _, ch := range input.Channels {
		if strings.EqualFold(strings.TrimSpace(ch), "push") {
			wantsPush = true
		}
	}
	if wantsPush {
		if createdBy == uuid.Nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "для задачи в приложении нужен вход"})
			return
		}
		input.Target = createdBy.String()
		if strings.TrimSpace(input.Channel) == "" {
			input.Channel = "push"
		}
	}

	item, err := h.svc.Create(r.Context(), input, createdBy)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

// Update меняет заголовок, активность или задержку повторов.
func (h *WatchTaskHandler) Update(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "наблюдение не настроено"})
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор"})
		return
	}

	var input watcher.UpdateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
		return
	}

	if !h.ownsTask(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "задача не найдена"})
		return
	}

	if err := h.svc.Update(r.Context(), id, input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Delete удаляет задачу.
func (h *WatchTaskHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "наблюдение не настроено"})
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор"})
		return
	}
	if !h.ownsTask(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "задача не найдена"})
		return
	}
	if err := h.svc.Delete(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось удалить задачу"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownsTask проверяет, что задача принадлежит вошедшему пользователю.
//
// Сверяем по списку адресата, а не отдельным запросом: правило видимости
// должно совпадать с List, иначе одна и та же задача окажется видимой, но
// нередактируемой. Без пользователя (служебный клиент) проверка не нужна.
func (h *WatchTaskHandler) ownsTask(r *http.Request, id uuid.UUID) bool {
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		return true
	}
	tasks, err := h.svc.ListForOwner(r.Context(), user.ID)
	if err != nil {
		return false
	}
	for _, task := range tasks {
		if task.ID == id {
			return true
		}
	}
	return false
}

// Hits отдаёт историю срабатываний задачи.
//
// GET /api/v1/watch-tasks/{id}/hits?limit=50&before=RFC3339
//
// Зачем это нужно: в списке задач видно только «срабатывала N раз», и
// человек не может проверить, не ошибается ли система. История показывает
// камеру, время и совпавший признак — по ним можно понять, было ли это
// ложное срабатывание.
func (h *WatchTaskHandler) Hits(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "наблюдение не настроено"})
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор"})
		return
	}
	// Чужую историю не показываем: по ней видно, где и когда человек был.
	if !h.ownsTask(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "задача не найдена"})
		return
	}

	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			limit = v
		}
	}

	// before — время самого раннего уже показанного срабатывания. Листаем
	// по времени, а не по смещению: новые записи не должны сдвигать
	// страницы и показывать одно и то же дважды.
	var before *time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		if t, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			before = &t
		}
	}

	items, err := h.svc.Hits(r.Context(), id, limit, before)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось прочитать историю"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": items})
}
