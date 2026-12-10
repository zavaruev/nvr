package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

type stubVoiceCameras struct{ cams []domain.Camera }

func (s stubVoiceCameras) List(context.Context) ([]domain.Camera, error) { return s.cams, nil }

type stubVoiceAudio struct{ byCamera map[uuid.UUID]*domain.AudioSettings }

func (s stubVoiceAudio) GetSettingsIfExists(_ context.Context, id uuid.UUID) (*domain.AudioSettings, error) {
	return s.byCamera[id], nil
}

func voiceRouter(token string, h *VoiceIntegrationHandler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1/integration/voice", VoiceIntegrationRouter(token, h))
	return r
}

// Список отдаёт только включённые и подключённые камеры, а адрес динамика
// и учётные данные появляются вместе: адрес без пароля камера отвергла бы 401,
// и комната слышала бы, но молчала.
func TestVoiceCamerasPayload(t *testing.T) {
	on := domain.Camera{ID: uuid.MustParse("e21e0a29-be66-4f2b-b245-e6383bbec74d"), Name: "livingroom", IP: "192.168.22.241", Enabled: true}
	off := domain.Camera{ID: uuid.New(), Name: "pantry", IP: "192.168.22.250", Enabled: false}
	untoggled := domain.Camera{ID: uuid.New(), Name: "kitchen", IP: "192.168.22.232", Enabled: true}
	noSpeaker := domain.Camera{ID: uuid.New(), Name: "balcony", IP: "192.168.22.246", Enabled: true}
	h := NewVoiceIntegrationHandler(
		stubVoiceCameras{cams: []domain.Camera{on, off, untoggled, noSpeaker}},
		stubVoiceAudio{byCamera: map[uuid.UUID]*domain.AudioSettings{
			on.ID:        {CameraID: on.ID, SpeakerEnabled: true, VoiceGatewayEnabled: true, VoiceGatewaySettings: map[string]any{"pause_endpoint": true}},
			off.ID:       {CameraID: off.ID, VoiceGatewayEnabled: true},
			untoggled.ID: {CameraID: untoggled.ID},
			noSpeaker.ID: {CameraID: noSpeaker.ID, VoiceGatewayEnabled: true},
		}},
		VoiceIntegrationOptions{
			NatsURL:  "nats://127.0.0.1:4222",
			RTSPBase: "rtsp://127.0.0.1:18554",
			Credentials: func(context.Context, uuid.UUID) (string, string, error) {
				return "root", "2441", nil
			},
		},
	)
	req := httptest.NewRequest("GET", "/api/v1/integration/voice/cameras", nil)
	req.Header.Set("X-Integration-Token", "secret")
	rec := httptest.NewRecorder()
	voiceRouter("secret", h).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Cameras []voiceCameraPayload `json:"cameras"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Выключенная и неподключённая камеры в ответ не попадают: шлюз поднял бы
	// комнату против выключенного потока или против того, что не просили.
	if len(body.Cameras) != 2 {
		t.Fatalf("expected 2 cameras (livingroom, balcony), got %+v", body.Cameras)
	}
	got := body.Cameras[0]
	if got.Name != "livingroom" || got.Stream != "livingroom" ||
		got.CameraID != on.ID.String() ||
		got.SourceURL != "rtsp://127.0.0.1:18554/"+on.ID.String() {
		t.Fatalf("bad identity fields: %+v", got)
	}
	if got.PlayAudioURL != "http://192.168.22.241/play_audio" ||
		got.PlayAudioUser != "root" || got.PlayAudioPassword != "2441" {
		t.Fatalf("bad playback fields: %+v", got)
	}
	if got.NatsURL != "nats://127.0.0.1:4222" || got.Settings["pause_endpoint"] != true {
		t.Fatalf("bad settings: %+v", got)
	}
	// Без разрешённого динамика адреса нет: обещать динамик, которого нет,
	// хуже, чем промолчать, — шлюз тогда остаётся на своём WebRTC-канале.
	if body.Cameras[1].Name != "balcony" || body.Cameras[1].PlayAudioURL != "" {
		t.Fatalf("a camera without a speaker must carry no play_audio url: %+v", body.Cameras[1])
	}
}

// Пустой токен закрывает вход целиком, неверный отвечает 401: тот же
// контракт, что у интеграции лиц.
func TestVoiceCamerasTokenIsRequired(t *testing.T) {
	h := NewVoiceIntegrationHandler(stubVoiceCameras{}, stubVoiceAudio{}, VoiceIntegrationOptions{})
	req := httptest.NewRequest("GET", "/api/v1/integration/voice/cameras", nil)
	rec := httptest.NewRecorder()
	voiceRouter("", h).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("empty token: status = %d, want 503", rec.Code)
	}

	req = httptest.NewRequest("GET", "/api/v1/integration/voice/cameras", nil)
	req.Header.Set("X-Integration-Token", "wrong")
	rec = httptest.NewRecorder()
	voiceRouter("secret", h).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", rec.Code)
	}
}
