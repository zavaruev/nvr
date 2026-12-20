package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/service"
)

// CameraSDHandler — SD-карта в самой камере: состояние, запись на карту,
// список клипов и их воспроизведение.
//
// Отдельно от прошивки и резервных копий: там предмет — файлы конфигурации,
// здесь — карта памяти, которую камера заполняет сама.
type CameraSDHandler struct {
	svc *service.CameraSDService
	// guard опознаёт пользователя и проверяет доступ к камере для файла
	// записи: тот открывается в теге <video>, а он не умеет передавать
	// заголовок Authorization, поэтому токен приходит в query.
	guard *AccessGuard
}

func NewCameraSDHandler(svc *service.CameraSDService) *CameraSDHandler {
	return &CameraSDHandler{svc: svc}
}

func (h *CameraSDHandler) WithGuard(g *AccessGuard) *CameraSDHandler {
	h.guard = g
	return h
}

// Status отдаёт состояние карты и настройки записи.
//
// GET /api/v1/cameras/{id}/sdcard
func (h *CameraSDHandler) Status(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	st, err := h.svc.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// SetRecords включает запись на карту и меняет её параметры.
//
// POST /api/v1/cameras/{id}/sdcard/records
func (h *CameraSDHandler) SetRecords(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	var in service.CameraSDRecordSettings
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный формат запроса"})
		return
	}
	if err := h.svc.SetRecords(r.Context(), id, in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Возвращаем свежее состояние: карточка сразу показывает, что настройка
	// применилась, а не осталось одно лишь «ok».
	st, err := h.svc.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Days отдаёт дни, за которые на карте есть записи.
//
// GET /api/v1/cameras/{id}/sdcard/days
func (h *CameraSDHandler) Days(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	days, err := h.svc.Days(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days})
}

// Clips отдаёт клипы за один день.
//
// GET /api/v1/cameras/{id}/sdcard/clips?day=YYYY-MM-DD
func (h *CameraSDHandler) Clips(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	day := r.URL.Query().Get("day")
	clips, err := h.svc.Clips(r.Context(), id, day)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"day": day, "clips": clips})
}

// File отдаёт клип с карты камеры браузеру, сохраняя Range.
//
// GET /api/v1/cameras/{id}/sdcard/file?day=YYYY-MM-DD&name=HH-MM.mp4&jwt=...
//
// Маршрут вне JWT-группы: файл открывается в теге <video>, а он не умеет
// передавать заголовок Authorization. Поэтому токен идёт в query, а
// пользователя и его доступ к камере проверяет guard.
func (h *CameraSDHandler) File(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	if h.guard == nil || h.guard.User(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "требуется авторизация"})
		return
	}
	// Один и тот же ответ на «нет камеры» и «камера не твоя»: иначе по коду
	// можно было бы перечислить существующие камеры.
	if !h.guard.Allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "запись не найдена"})
		return
	}

	q := r.URL.Query()
	day := q.Get("day")
	name := q.Get("name")
	resp, err := h.svc.OpenFile(r.Context(), id, day, name, r.Header.Get("Range"))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "камера не отдала файл записи (код " + strconv.Itoa(resp.StatusCode) + ")",
		})
		return
	}

	// Заголовки камеры пересказываем как есть: именно по Content-Range и
	// Accept-Ranges браузер решает, можно ли перематывать клип.
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "video/mp4")
	}
	// Скачивание отдаём с осмысленным именем: иначе браузер сохранит файл
	// без расширения и открыть его будет нечем.
	if q.Get("download") != "" {
		w.Header().Set("Content-Disposition",
			`attachment; filename="`+day+`_`+name+`"`)
	}
	w.WriteHeader(resp.StatusCode)

	// Копируем кусками и сбрасываем буфер: без сброса браузер получает
	// видео рывками, а <video> решает, что камера не тянет поток.
	buf := make([]byte, 64*1024)
	flusher, _ := w.(http.Flusher)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				// Обрыв на середине уже отдаём как есть: заголовки ушли,
				// поменять код ответа нельзя.
				return
			}
			return
		}
	}
}
