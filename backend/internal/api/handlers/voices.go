package handlers

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	natspkg "github.com/nvr/backend/internal/nats"
)

// VoiceEmbedder считает вектор говорящего по записанному звуку. Считает
// детектор (там модель и декодер), здесь — только вызов: интерфейс, а не
// конкретный клиент, чтобы обработчик проверялся без NATS.
type VoiceEmbedder interface {
	Embed(ctx context.Context, audio []byte) (natspkg.VoiceEmbedding, error)
}

// WithSpeaker подключает расчёт вектора голоса по файлу.
func (h *RecognitionHandler) WithSpeaker(s VoiceEmbedder) *RecognitionHandler {
	h.speaker = s
	return h
}

// --- Голосовые отпечатки (кто сказал) ---

// ListVoices возвращает справочник голосов.
// GET /api/v1/voices?all=true&face_id=<uuid>
func (h *RecognitionHandler) ListVoices(w http.ResponseWriter, r *http.Request) {
	withDisabled := r.URL.Query().Get("all") == "true"

	// face_id — фильтр карточки человека из единой картотеки: карточке
	// нужны только её эталоны. Невалидный UUID — ошибка запроса, а не
	// пустой список: пустой ответ выглядел бы как «голосов у человека
	// нет», и оператор искал бы несуществующую проблему в данных.
	var faceID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("face_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid face_id"})
			return
		}
		faceID = &parsed
	}

	voices, err := h.repo.ListVoices(r.Context(), withDisabled, faceID)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"voices": voices, "total": len(voices)})
}

// CreateVoice записывает эталон голоса по событию речи: «это сказал himik».
//
// Вектор берётся у самого события (audio_events.speaker_embedding): детектор
// посчитал его, когда распознал фразу, и пересчитывать звук по хранилищу
// незачем. Событие без вектора (короткая фраза, модель была не готова) —
// 400 с понятной причиной: эталон из ничего не сделать.
// POST /api/v1/voices
func (h *RecognitionHandler) CreateVoice(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateVoicePrintRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя обязательно"})
		return
	}
	if req.EventID == uuid.Nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "event_id обязателен"})
		return
	}

	emb, model, err := h.repo.VoiceEmbeddingForEvent(r.Context(), req.EventID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": "у события нет отпечатка голоса"})
		return
	}

	voice := &domain.VoicePrint{
		Name:      req.Name,
		UserID:    req.UserID,
		FaceID:    req.FaceID,
		Embedding: emb,
		Model:     model,
		Enabled:   true,
	}
	if err := h.repo.CreateVoicePrint(r.Context(), voice); err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, voice)
}

// UpdateVoice переименовывает эталон и привязывает его к учётной записи
// и карточке человека из единой картотеки.
//
// Привязка к пользователю — то, из-за чего голос и живёт в справочнике:
// по ней сценарий понимает «пришла Катя», не перечисляя её голос в
// условиях, и она же связывает голос с лицом владельца (require_face_sec).
// Отвязать тоже можно: user_id = null, face_id = null. Enabled в запросе
// необязателен: без него включение эталона не меняется.
// PUT /api/v1/voices/{id}
func (h *RecognitionHandler) UpdateVoice(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	var req domain.UpdateVoicePrintRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя обязательно"})
		return
	}

	voice, err := h.repo.UpdateVoicePrint(r.Context(), id, name, req.UserID, req.FaceID, req.Enabled)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, voice)
}

// DeleteVoice удаляет эталон голоса.
// DELETE /api/v1/voices/{id}
func (h *RecognitionHandler) DeleteVoice(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.repo.DeleteVoicePrint(r.Context(), id); err != nil {
		writeRecognitionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateVoiceFromAudio записывает эталон голоса из загруженного файла:
// голосовое из мессенджера, запись с телефона, любой формат, который
// понимает ffmpeg (ogg, mp3, m4a, wav).
//
// Это дополняет запись по событию речи: эталон можно завести, не дожидаясь,
// пока человек что-то скажет перед камерой.
// POST /api/v1/voices/from-audio  (multipart: file, name, user_id, face_id)
func (h *RecognitionHandler) CreateVoiceFromAudio(w http.ResponseWriter, r *http.Request) {
	if h.speaker == nil {
		writeJSON(w, http.StatusServiceUnavailable,
			map[string]string{"error": "расчёт вектора голоса недоступен"})
		return
	}
	// 8 МБ хватает с запасом: минута речи в mp3 — около мегабайта, а
	// загружать часовую запись ради эталона смысла нет.
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": "ожидается форма с файлом"})
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя обязательно"})
		return
	}
	var userID *uuid.UUID
	if raw := strings.TrimSpace(r.FormValue("user_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		userID = &parsed
	}
	var faceID *uuid.UUID
	if raw := strings.TrimSpace(r.FormValue("face_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid face_id"})
			return
		}
		faceID = &parsed
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "файл не передан"})
		return
	}
	defer file.Close()
	audio, err := io.ReadAll(io.LimitReader(file, 8<<20))
	if err != nil || len(audio) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "файл пуст"})
		return
	}

	res, err := h.speaker.Embed(r.Context(), audio)
	if err != nil {
		// Короткая запись или не декодировалась: это ошибка запроса, а не
		// сбой сервера, и человеку надо сказать, что не так.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(res.Vector) == 0 {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": "не удалось посчитать отпечаток голоса"})
		return
	}
	// Ворота качества стоят здесь, а не в детекторе: плохой звук всё равно
	// даёт какой-то вектор, но эталон из него потом тянет центроид группы
	// и мешает узнавать человека. Отказ на записи честнее, чем молчаливая
	// порча галереи.
	if msg := voiceAudioQualityError(res); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	voice := &domain.VoicePrint{
		Name:      name,
		UserID:    userID,
		FaceID:    faceID,
		Embedding: res.Vector,
		Model:     res.Model,
		Enabled:   true,
	}
	if err := h.repo.CreateVoicePrint(r.Context(), voice); err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, voice)
}

// voiceAudioQualityError возвращает причину отказа записи эталона по
// метрикам звука или пустую строку, если запись годится.
//
// Каждая проверка смотрит только своё поле и только когда оно пришло:
// у старого детектора метрик нет вовсе, и ворота по отсутствующим
// данным отклоняли бы валидные записи. Пороги: короче секунды CAM++
// даёт неустойчивый вектор (тот же минимум, что в детекторе), пик ниже
// 0.009 — речь не разобрать на фоне шума камеры, клиппинга больше
// процента — запись искажена и вектор врёт про тембр.
func voiceAudioQualityError(res natspkg.VoiceEmbedding) string {
	if res.DurationSec != nil && *res.DurationSec < 1.0 {
		return "запись слишком короткая для отпечатка голоса"
	}
	if res.Peak != nil && *res.Peak < 0.009 {
		return "слишком тихая запись: говорите ближе к микрофону или громче"
	}
	if res.ClipFrac != nil && *res.ClipFrac > 0.01 {
		return "много клиппинга: запись искажена"
	}
	return ""
}
