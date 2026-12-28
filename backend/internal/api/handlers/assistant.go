package handlers

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/telegrambot"
)

// AssistantHandler — чат с системой для мобильного приложения.
//
// Логика ответа живёт в пакете telegrambot: решения «что было у калитки»,
// подсчёт событий и поиск записи одинаковы в мессенджере и в приложении.
// Здесь только транспорт: JSON вместо сообщений, отдельные запросы за
// файлом и озвучкой.
type AssistantHandler struct {
	bot   *telegrambot.Bot
	files StoredFileReader
	// recordPath и snapshotPath достают путь по идентификатору: приложение
	// просит файл отдельным запросом, когда ответ уже получен.
	recordPath   func(ctx context.Context, id uuid.UUID) (cameraID uuid.UUID, path string, err error)
	snapshotPath func(ctx context.Context, id uuid.UUID) (cameraID uuid.UUID, path string, err error)
	guard        *AccessGuard
}

// StoredFileReader читает сохранённый файл: локальный путь или MinIO.
type StoredFileReader interface {
	ReadStoredFile(ctx context.Context, storedPath string) ([]byte, int64, error)
}

// NewAssistantHandler собирает обработчик чата.
func NewAssistantHandler(bot *telegrambot.Bot, files StoredFileReader,
	recordPath, snapshotPath func(context.Context, uuid.UUID) (uuid.UUID, string, error),
) *AssistantHandler {
	return &AssistantHandler{
		bot: bot, files: files,
		recordPath: recordPath, snapshotPath: snapshotPath,
	}
}

// WithGuard подключает проверку прав на камеру.
func (h *AssistantHandler) WithGuard(g *AccessGuard) *AssistantHandler {
	h.guard = g
	return h
}

// Ask отвечает на вопрос из приложения.
//
// POST /api/v1/assistant/ask  {"text": "что было во дворе"}
// → {"text": "...", "media": {"kind": "video", ...}}
func (h *AssistantHandler) Ask(w http.ResponseWriter, r *http.Request) {
	if h.bot == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "помощник не настроен: заполните Telegram-бота в настройках",
		})
		return
	}

	var req struct {
		Text string `json:"text"`
		// CameraID — область вопроса: карточка камеры спрашивает про себя,
		// и человеку не нужно называть камеру словами. Это важно не только
		// для удобства: распознавание речи ошибается в названиях («забор» →
		// «замор»), и без области такие вопросы уходили не туда.
		CameraID string `json:"camera_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "пустой вопрос"})
		return
	}

	// Модель может думать секунды: свой предел, чтобы приложение не висело.
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	answer := h.bot.AnswerForClientVisibleAs(ctx, text, assistantUserID(r),
		scopeCamera(req.CameraID, h.guard, r), h.visibleCameras(r))
	writeJSON(w, http.StatusOK, answer)
}

// Speech озвучивает текст.
//
// POST /api/v1/assistant/speech  {"text": "..."} → audio/ogg
func (h *AssistantHandler) Speech(w http.ResponseWriter, r *http.Request) {
	if h.bot == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "помощник не настроен",
		})
		return
	}

	// Текст можно прислать и GET-параметром: плеер в приложении умеет
	// играть по адресу с заголовком авторизации, а POST ему недоступен.
	text := strings.TrimSpace(r.URL.Query().Get("text"))
	if text == "" {
		var req struct {
			Text string `json:"text"`
		}
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
			return
		}
		text = strings.TrimSpace(req.Text)
	}
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "пустой текст"})
		return
	}
	// Озвучивать имеет смысл только ответ: длинные простыни не читают.
	if len([]rune(text)) > 1000 {
		text = string([]rune(text)[:1000])
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	audio, err := h.bot.SpeakForClient(ctx, text)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "синтез речи недоступен: " + err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "audio/ogg")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(audio)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(audio)
}

// Voice принимает запись вопроса и отвечает на него.
//
// POST /api/v1/assistant/voice, multipart/form-data, поле audio
// → {"transcript": "...", "text": "...", "media": {...}}
//
// Распознавание идёт в детекторе: там модель речи и видеокарта. Здесь
// только приём файла и тот же путь ответа, что у текстового вопроса.
func (h *AssistantHandler) Voice(w http.ResponseWriter, r *http.Request) {
	if h.bot == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "помощник не настроен",
		})
		return
	}

	// 10 МБ: голосовое на минуту — это сотни килобайт, запас нужен на
	// разные форматы записи с телефона (m4a, aac, wav).
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "не удалось прочитать запись",
		})
		return
	}
	file, _, err := r.FormFile("audio")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нет поля audio"})
		return
	}
	defer file.Close()

	audio, err := io.ReadAll(io.LimitReader(file, 10<<20))
	if err != nil || len(audio) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "пустая запись"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	transcript, err := h.bot.TranscribeForClient(ctx, audio)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "не удалось распознать речь: " + err.Error(),
		})
		return
	}
	transcript = strings.TrimSpace(transcript)
	if transcript == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "речь не разобрал — попробуйте записать ближе к микрофону",
		})
		return
	}

	// Область камеры приходит полем формы, если запись сделана из карточки
	// камеры: тогда камеру не нужно называть голосом.
	answer := h.bot.AnswerForClientVisibleAs(ctx, transcript, assistantUserID(r),
		scopeCamera(r.FormValue("camera_id"), h.guard, r), h.visibleCameras(r))
	writeJSON(w, http.StatusOK, map[string]any{
		"transcript": transcript,
		"text":       answer.Text,
		"media":      answer.Media,
		"proposal":   answer.Proposal,
	})
}

// visibleCameras — какие камеры пользователь видит из приложения.
//
// Нужно живому кадру: камера для «посмотри, что сейчас» выбирается по
// названию из вопроса, а проверить право потом некому — файл приходит
// в самом ответе, а не отдельным запросом, как запись архива.
func (h *AssistantHandler) visibleCameras(r *http.Request) *telegrambot.CameraVisible {
	if h.guard == nil {
		// Проверка прав не собрана — ведём себя как раньше: ограничений нет.
		return &telegrambot.CameraVisible{All: true}
	}
	all, ids := h.guard.AllowedCameraIDs(r)
	return &telegrambot.CameraVisible{All: all, IDs: ids}
}

// scopeCamera проверяет камеру из запроса и превращает её в область вопроса.
//
// Пустая строка или кривой идентификатор означают «без области»: отвечать
// по всей системе. Чужую камеру тоже не берём — права проверяет AccessGuard,
// и подставлять в вопрос камеру, которую человек не видит, нельзя.
func scopeCamera(raw string, guard *AccessGuard, r *http.Request) uuid.UUID {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return uuid.Nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil
	}
	if guard != nil && !guard.Allows(r, id) {
		return uuid.Nil
	}
	return id
}

// Media отдаёт файл, который помощник прислал в ответ.
//
// GET /api/v1/assistant/media/{kind}/{id}, kind = recording | event
func (h *AssistantHandler) Media(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор"})
		return
	}

	var lookup func(context.Context, uuid.UUID) (uuid.UUID, string, error)
	switch kind {
	case "recording":
		lookup = h.recordPath
	case "event":
		lookup = h.snapshotPath
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "неизвестный тип файла"})
		return
	}
	if lookup == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "хранилище недоступно"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	cameraID, path, err := lookup(ctx, id)
	if err != nil || path == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "файл не найден"})
		return
	}

	// Права: тот же файл, что в архиве и событиях. Без проверки любой
	// пользователь скачал бы запись камеры, к которой не имеет доступа.
	if h.guard != nil && !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "нет доступа к камере"})
		return
	}

	if strings.HasPrefix(path, "local:") {
		// Локальный файл отдаём потоком: клип бывает в сотни мегабайт, и
		// читать его в память ради одного запроса незачем.
		full := strings.TrimPrefix(path, "local:")
		f, err := os.Open(full)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "файл недоступен"})
			return
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", contentTypeFor(full))
		// ServeContent умеет Range: приложение сможет перемотать клип.
		http.ServeContent(w, r, filepath.Base(full), info.ModTime(), f)
		return
	}

	if h.files == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "хранилище недоступно"})
		return
	}
	data, _, err := h.files.ReadStoredFile(ctx, path)
	if err != nil || len(data) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "файл недоступен"})
		return
	}
	w.Header().Set("Content-Type", contentTypeFor(path))
	_, _ = w.Write(data)
}

// assistantUserID достаёт пользователя из токена.
//
// Нужен задачам наблюдения: адресат в приложении — это учётная запись,
// а не чат. Без пользователя (старый клиент) помощник отвечает как раньше,
// но поставить задачу не сможет.
func assistantUserID(r *http.Request) uuid.UUID {
	if user := middleware.UserFromContext(r.Context()); user != nil {
		return user.ID
	}
	return uuid.Nil
}

// contentTypeFor угадывает тип по расширению.
//
// Без явного типа Go поставит application/octet-stream, и браузер или
// плеер в приложении откажется показывать файл.
func contentTypeFor(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	switch ext {
	case ".mp4":
		return "video/mp4"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	}
	return "application/octet-stream"
}
