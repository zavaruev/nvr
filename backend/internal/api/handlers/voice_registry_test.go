package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// stubVoiceSampleRepo -- картотека в памяти. Встроенный интерфейс даёт
// остальные методы: тест, который дотронется до них, упадёт на nil, и это
// честный сигнал, что проверка вышла за задуманный сценарий.
type stubVoiceSampleRepo struct {
	voiceSampleRepo
	face domain.KnownFace
}

func (s *stubVoiceSampleRepo) GetFaceByName(context.Context, string) (*domain.KnownFace, error) {
	return &s.face, nil
}

type stubVoiceMatcher struct {
	scores      map[string]float64
	invalidated bool
}

func (s *stubVoiceMatcher) MatchScores([]float32) map[string]float64 { return s.scores }
func (s *stubVoiceMatcher) Threshold() float64                       { return 0.4 }
func (s *stubVoiceMatcher) Invalidate()                              { s.invalidated = true }

func TestIdentifyVectorCarriesHonorific(t *testing.T) {
	repo := &stubVoiceSampleRepo{face: domain.KnownFace{
		ID: uuid.New(), Name: "Alexander", Honorific: "мэм", Enabled: true,
	}}
	h := NewVoiceRegistryHandler(repo, nil, &stubVoiceMatcher{
		scores: map[string]float64{"Alexander": 0.8},
	})

	res := h.identifyVector(context.Background(), []float32{1, 0})
	if res.Person != "alexander" || res.DisplayName != "Alexander" || res.Honorific != "мэм" {
		t.Fatalf("карточка говорящего собрана неверно: %+v", res)
	}
	if res.Confidence != 0.8 {
		t.Fatalf("уверенность = %v, ожидали 0.8", res.Confidence)
	}
}

func TestIdentifyVectorBelowThresholdIsUnknown(t *testing.T) {
	repo := &stubVoiceSampleRepo{face: domain.KnownFace{Name: "Alexander", Honorific: "мэм"}}
	h := NewVoiceRegistryHandler(repo, nil, &stubVoiceMatcher{
		scores: map[string]float64{"Alexander": 0.2},
	})

	res := h.identifyVector(context.Background(), []float32{1, 0})
	if res.Person != "unknown" || res.Honorific != "" {
		t.Fatalf("ниже порога нельзя приписывать человеку реплику: %+v", res)
	}
}

// Выключатель должен быть закрыт по умолчанию: без явного true NVR ведёт
// себя как апстрим, и наша надстройка не включается случайно.
func TestVoiceRegistryEnabledFromEnv(t *testing.T) {
	t.Setenv("VOICE_REGISTRY_ENABLED", "")
	if VoiceRegistryEnabledFromEnv() {
		t.Fatal("пустое значение должно означать «выключено»")
	}
	for _, v := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Setenv("VOICE_REGISTRY_ENABLED", v)
		if !VoiceRegistryEnabledFromEnv() {
			t.Fatalf("%q должно включать", v)
		}
	}
	for _, v := range []string{"0", "false", "no", "off", "disabled"} {
		t.Setenv("VOICE_REGISTRY_ENABLED", v)
		if VoiceRegistryEnabledFromEnv() {
			t.Fatalf("%q не должно включать", v)
		}
	}
}

func TestQualityReasonGatesBadRecordings(t *testing.T) {
	h := &VoiceRegistryHandler{minDuration: 1, minPeak: 300, maxClip: 0.01}

	cases := []struct {
		name  string
		reply domain.VoiceEmbedReply
		want  bool
	}{
		{"good", domain.VoiceEmbedReply{DurationSec: 2, Peak: 5000}, false},
		{"short", domain.VoiceEmbedReply{DurationSec: 0.5, Peak: 5000}, true},
		{"quiet", domain.VoiceEmbedReply{DurationSec: 2, Peak: 100}, true},
		{"clipped", domain.VoiceEmbedReply{DurationSec: 2, Peak: 30000, ClipFrac: 0.2}, true},
	}
	for _, c := range cases {
		got := h.qualityReason(c.reply) != ""
		if got != c.want {
			t.Errorf("%s: отказ = %v, ожидали %v", c.name, got, c.want)
		}
	}
}

// Пути identity (/api/profiles) и основной API (/api/v1) живут на одном
// роутере: если chi не допускает такое соседство, сервер упадёт при старте,
// а не на запросе -- поэтому проверяем сборку роутера целиком.
func TestIdentityCompatRoutesCoexistWithV1(t *testing.T) {
	r := chi.NewRouter()
	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/health", func(http.ResponseWriter, *http.Request) {})
	})
	h := NewVoiceRegistryHandler(&stubVoiceSampleRepo{}, nil, &stubVoiceMatcher{})
	r.Group(IdentityCompatRouter("token", h))
	r.Group(VoiceRegistryRouter("token", h))

	found := map[string]bool{}
	if err := chi.Walk(r, func(_, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		found[route] = true
		return nil
	}); err != nil {
		t.Fatalf("обход роутера: %v", err)
	}
	if !found["/api/profiles"] || !found["/api/v1/health"] {
		t.Fatalf("маршруты не собрались: %v", found)
	}
}

func TestProfileViewMapsTheCardIndexToIdentityShape(t *testing.T) {
	f := domain.KnownFace{
		Name: "Alexander", Honorific: "мэм",
		TelegramChatIDs: "111,222", TTSVoice: "baya", Note: "оператор",
	}
	v := profileView(f, 3, true)
	if v.Key != "alexander" || !v.VoiceEnrolled || !v.FaceEnrolled {
		t.Fatalf("карточка профиля неверна: %+v", v)
	}
	if len(v.TelegramChatIDs) != 2 || v.TelegramChatIDs[1] != "222" {
		t.Fatalf("чаты разобраны неверно: %v", v.TelegramChatIDs)
	}
}
