package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// SpeakHandler — озвучка фраз на динамике камеры.
//
// Отдельно от AudioHandler: там настройки звука и живой разговор
// оператора, здесь — текст, который система произносит сама. Разные
// сценарии использования, разные права (озвучка может быть разрешена
// без двусторонней связи).
type SpeakHandler struct {
	svc *service.SpeakService
}

func NewSpeakHandler(svc *service.SpeakService) *SpeakHandler {
	return &SpeakHandler{svc: svc}
}

// SpeakRequest — что прислал клиент.
type SpeakRequest struct {
	Text string `json:"text"`
	// Voice — голос Silero. Пусто — голос по умолчанию из настроек.
	Voice string `json:"voice,omitempty"`
}

// Speak произносит текст на динамике камеры.
// POST /api/v1/cameras/{id}/speak
func (h *SpeakHandler) Speak(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req SpeakRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}

	res, err := h.svc.Speak(r.Context(), id, req.Text, req.Voice)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrNoSpeaker):
			// 501, а не 400: запрос корректен, но камера этого не умеет —
			// интерфейс по этому коду прячет кнопку.
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}

	log.Info().Str("camera_id", id.String()[:8]).Int("queued", res.Queued).
		Float64("seconds", res.Seconds).Msg("фраза поставлена на динамик камеры")

	// 202: фраза принята и зазвучит, но синтез и проигрывание идут уже
	// после ответа. Оператору ждать нечего.
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued":  true,
		"seconds": res.Seconds,
		"pending": res.Queued,
	})
}

// Voices отдаёт список голосов для выбора в интерфейсе — только те,
// что умеет текущий синтезатор (детекторный путь знает лишь русские).
// GET /api/v1/tts/voices
func (h *SpeakHandler) Voices(w http.ResponseWriter, r *http.Request) {
	voices := service.TTSVoices
	if h.svc != nil {
		voices = h.svc.Voices()
	}
	writeJSON(w, http.StatusOK, map[string]any{"voices": voices})
}
