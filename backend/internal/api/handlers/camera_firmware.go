package handlers

import (
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/service"
)

// CameraFirmwareHandler — обновление прошивок камер и хранилище образов.
//
// Два предмета в одном обработчике намеренно: проверка обновлений и
// установка образа с нашего сервера — это один и тот же вопрос «какая
// прошивка сейчас и что можно поставить», и ответ на него собирается из
// двух источников — самой камеры и нашего каталога образов.
type CameraFirmwareHandler struct {
	svc *service.CameraFirmwareService
	// backups — резервные копии настроек. Перед обновлением проверяем, что
	// копия есть: прошивка может сбросить настройки камеры, и без копии
	// оператор потерял бы их безвозвратно.
	backups *service.CameraBackupService
	// baseURL — адрес сервера, по которому образ скачает сама камера.
	// Не адрес, по которому зашёл интерфейс: он может быть внешним или
	// локальным для браузера, а камера живёт в своей сети.
	baseURL string
}

func NewCameraFirmwareHandler(svc *service.CameraFirmwareService) *CameraFirmwareHandler {
	return &CameraFirmwareHandler{svc: svc}
}

// WithBackups подключает проверку резервной копии перед обновлением.
func (h *CameraFirmwareHandler) WithBackups(b *service.CameraBackupService) *CameraFirmwareHandler {
	h.backups = b
	return h
}

// WithBaseURL задаёт адрес сервера для скачивания образов камерами.
func (h *CameraFirmwareHandler) WithBaseURL(base string) *CameraFirmwareHandler {
	h.baseURL = strings.TrimRight(base, "/")
	return h
}

// cameraBase — адрес, по которому камеры достают наш сервер.
func (h *CameraFirmwareHandler) cameraBase(r *http.Request) string {
	if h.baseURL != "" {
		return h.baseURL
	}
	// Из запроса берём только как запасной путь: интерфейс мог зайти через
	// локальный адрес или внешний прокси, и камера по нему не попадёт.
	return "http://" + r.Host
}

// Status отдаёт состояние прошивки камеры и доступные сборки.
//
// GET /api/v1/cameras/{id}/firmware
func (h *CameraFirmwareHandler) Status(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	st, err := h.svc.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Update запускает обновление прошивки камеры.
//
// POST /api/v1/cameras/{id}/firmware
//
// Ответ означает «камера приняла команду»: прошивка идёт минуты, и
// дожидаться её в HTTP-запросе нельзя. Состояние после этого — тем же
// Status, когда камера вернётся в сеть.
func (h *CameraFirmwareHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	var in service.CameraFirmwareUpdate
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Без резервной копии обновление не запускаем: прошивка переписывает
	// раздел целиком, и настройки камеры могут пропасть (так и случилось
	// на камере «на гараже» при переходе на сборку с четырьмя блоками
	// overlay). Копия обязательна и для штатной сборки, и для нашего образа.
	if h.backups != nil {
		has, err := h.backups.HasAny(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !has {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "сначала сделайте резервную копию настроек камеры: обновление может их сбросить",
			})
			return
		}
	}
	if in.Image != "" {
		in.URL = h.cameraBase(r) + "/firmware/cameras/" + in.Image
	}
	if err := h.svc.StartUpdate(r.Context(), id, in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"started": true})
}

// ListImages — образы прошивок камер, загруженные на сервер.
//
// GET /api/v1/firmware/cameras
func (h *CameraFirmwareHandler) ListImages(w http.ResponseWriter, r *http.Request) {
	images, err := h.svc.ListImages()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, images)
}

// UploadImage принимает образ прошивки от оператора.
//
// POST /api/v1/firmware/cameras
//
// Файл — телом запроса, имя — заголовком X-Firmware-Name: так образ можно
// отдать потоком, не собирая multipart-форму (как у образов СКУД).
func (h *CameraFirmwareHandler) UploadImage(w http.ResponseWriter, r *http.Request) {
	name := r.Header.Get("X-Firmware-Name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "не указано имя файла прошивки",
		})
		return
	}
	// Образ OpenIPC занимает до 16 МБ (весь раздел firmware); лимит с
	// запасом, но без него тело запроса можно было бы читать бесконечно.
	const maxUpload = 24 << 20
	data, err := io.ReadAll(io.LimitReader(r.Body, maxUpload+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "не удалось прочитать файл"})
		return
	}
	if len(data) > maxUpload {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": "файл слишком большой для образа прошивки камеры",
		})
		return
	}
	img, err := h.svc.SaveImage(name, data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, img)
}

// DeleteImage удаляет образ с сервера.
//
// DELETE /api/v1/firmware/cameras/{name}
func (h *CameraFirmwareHandler) DeleteImage(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := h.svc.DeleteImage(name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// DownloadImage отдаёт образ камере.
//
// GET /firmware/cameras/{name}
//
// Без проверки входа намеренно: камера не имеет учётной записи на сервере,
// а сам образ — не секрет. Проверка входа здесь лишь сломала бы
// обновление: sysupgrade не умеет прикладывать наши токены.
func (h *CameraFirmwareHandler) DownloadImage(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	f, img, err := h.svc.OpenImage(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+img.Name+"\"")
	http.ServeContent(w, r, img.Name, img.Uploaded, f)
}
