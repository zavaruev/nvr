package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
)

// voiceCameraSource отдаёт камеры: список нужен, чтобы отобрать включённые.
type voiceCameraSource interface {
	List(ctx context.Context) ([]domain.Camera, error)
}

// voiceAudioSource читает настройки звука БЕЗ создания строки: у камеры без
// строки настроек голосовой шлюз не настраивали, и заводить её из чтения
// нельзя.
type voiceAudioSource interface {
	GetSettingsIfExists(ctx context.Context, cameraID uuid.UUID) (*domain.AudioSettings, error)
}

// VoiceIntegrationOptions собирает то, что зависит от установки, а не от
// камеры: адреса и доступ к учётным данным.
type VoiceIntegrationOptions struct {
	// NatsURL передаётся шлюзу, чтобы публикация wake-событий не требовала
	// ещё одной переменной окружения на камере.
	NatsURL string
	// RTSPBase — адрес RTSP go2rtc (например rtsp://127.0.0.1:18554).
	// Из него строится АЛИАС внутреннего потока камеры.
	RTSPBase string
	// Credentials отдаёт логин/пароль камеры для её динамика (/play_audio).
	Credentials func(ctx context.Context, id uuid.UUID) (string, string, error)
}

// VoiceIntegrationHandler отдаёт голосовому шлюзу список камер, которые к
// нему подключены, вместе с настройками комнат.
type VoiceIntegrationHandler struct {
	cameras voiceCameraSource
	audio   voiceAudioSource
	opts    VoiceIntegrationOptions
}

func NewVoiceIntegrationHandler(cameras voiceCameraSource, audio voiceAudioSource, opts VoiceIntegrationOptions) *VoiceIntegrationHandler {
	return &VoiceIntegrationHandler{cameras: cameras, audio: audio, opts: opts}
}

// voiceCameraPayload — контракт с голосовым шлюзом (nvr_voice_config.py).
// Ключи менять нельзя без правки обеих сторон: шлюз разбирает их по имени.
type voiceCameraPayload struct {
	Name              string         `json:"name"`
	CameraID          string         `json:"camera_id"`
	Stream            string         `json:"stream"`
	SourceURL         string         `json:"source_url"`
	PlayAudioURL      string         `json:"play_audio_url,omitempty"`
	PlayAudioUser     string         `json:"play_audio_user,omitempty"`
	PlayAudioPassword string         `json:"play_audio_password,omitempty"`
	NatsURL           string         `json:"nats_url,omitempty"`
	Settings          map[string]any `json:"settings"`
}

// buildVoiceCamera собирает ответ по одной камере. Чистая функция: правила
// проверяются без базы и без сети.
func buildVoiceCamera(cam domain.Camera, s *domain.AudioSettings, user, password, natsURL, rtspBase string) voiceCameraPayload {
	settings := s.VoiceGatewaySettings
	if settings == nil {
		settings = map[string]any{}
	}
	p := voiceCameraPayload{
		Name:      cam.Name,
		CameraID:  cam.ID.String(),
		Stream:    cam.Name,
		SourceURL: strings.TrimSuffix(rtspBase, "/") + "/" + cam.ID.String(),
		NatsURL:   natsURL,
		Settings:  settings,
	}
	// Адрес динамика и учётные данные выдаются вместе: адрес без пароля
	// камера отвергла бы 401, и комната слышала бы, но молчала.
	if s.SpeakerEnabled && cam.IP != "" {
		p.PlayAudioURL = "http://" + cam.IP + "/play_audio"
		p.PlayAudioUser = user
		p.PlayAudioPassword = password
	}
	return p
}

// List отдаёт подключённые камеры.
// GET /api/v1/integration/voice/cameras
func (h *VoiceIntegrationHandler) List(w http.ResponseWriter, r *http.Request) {
	cams, err := h.cameras.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]voiceCameraPayload, 0, len(cams))
	for _, cam := range cams {
		// Выключенная камера — «не в работе» по определению самого NVR:
		// её поток не поднят, и комната шлюза осталась бы глухой.
		if !cam.Enabled {
			continue
		}
		s, err := h.audio.GetSettingsIfExists(r.Context(), cam.ID)
		if err != nil {
			log.Warn().Err(err).Str("camera_id", cam.ID.String()[:8]).
				Msg("голосовой шлюз: настройки звука камеры не прочитаны")
			continue
		}
		if s == nil || !s.VoiceGatewayEnabled {
			continue
		}
		user, password := "", ""
		if h.opts.Credentials != nil {
			if u, p, err := h.opts.Credentials(r.Context(), cam.ID); err == nil {
				user, password = u, p
			} else {
				// Камера без учётных данных ещё может отвечать, если пароль
				// не нужен; отказ чтения не должен прятать комнату целиком.
				log.Warn().Err(err).Str("camera_id", cam.ID.String()[:8]).
					Msg("голосовой шлюз: учётные данные камеры не прочитаны")
			}
		}
		out = append(out, buildVoiceCamera(cam, s, user, password, h.opts.NatsURL, h.opts.RTSPBase))
	}
	writeJSON(w, http.StatusOK, map[string]any{"cameras": out})
}

// VoiceIntegrationRouter собирает группу маршрутов с проверкой токена.
// Отдельно, чтобы тест мог собрать роутер без всего сервера.
func VoiceIntegrationRouter(token string, h *VoiceIntegrationHandler) func(chi.Router) {
	return func(r chi.Router) {
		r.Use(IntegrationAuth(token))
		r.Get("/cameras", h.List)
	}
}
