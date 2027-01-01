package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// voiceTestRepo — заглушка справочников распознавания для тестов голоса.
type voiceTestRepo struct {
	settings *domain.RecognitionSettings
	voices   []domain.VoicePrint
	emb      map[string][]float32
}

func (r *voiceTestRepo) FaceEmbeddings(context.Context) (map[string][]float32, error) {
	return nil, nil
}
func (r *voiceTestRepo) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return nil, nil
}
func (r *voiceTestRepo) ListFaces(context.Context, bool) ([]domain.KnownFace, error) {
	return nil, nil
}
func (r *voiceTestRepo) ListPlates(context.Context, bool) ([]domain.KnownPlate, error) {
	return nil, nil
}
func (r *voiceTestRepo) GetRecognitionSettings(context.Context) (*domain.RecognitionSettings, error) {
	return r.settings, nil
}
func (r *voiceTestRepo) VoiceEmbeddings(context.Context) (map[string][]float32, error) {
	return r.emb, nil
}
func (r *voiceTestRepo) ListVoices(context.Context, bool) ([]domain.VoicePrint, error) {
	return r.voices, nil
}

func voiceRepoFixture(threshold float64, enabled bool) (*voiceTestRepo, uuid.UUID) {
	userID := uuid.New()
	id := uuid.New()
	repo := &voiceTestRepo{
		settings: &domain.RecognitionSettings{
			Voices: domain.VoiceRecognitionSettings{Enabled: enabled, Threshold: threshold},
		},
		voices: []domain.VoicePrint{{
			ID: id, Name: "himik", UserID: &userID, UserName: "admin", Enabled: true,
		}},
		emb: map[string][]float32{id.String(): {1, 0, 0}},
	}
	return repo, userID
}

// TestMatchVoiceFindsOwner: вектор фразы, похожий на эталон, даёт имя и
// пользователя — по ним работает сценарий «свой голос сказал …».
func TestMatchVoiceFindsOwner(t *testing.T) {
	repo, userID := voiceRepoFixture(0.5, true)
	svc := NewRecognitionService(repo)

	res := svc.MatchVoice(context.Background(), []float32{0.98, 0.2, 0})
	if res.Type != domain.MatchKnown {
		t.Fatalf("ожидалось совпадение, получено %+v", res)
	}
	if res.Name != "himik" {
		t.Errorf("имя %q, ожидалось himik", res.Name)
	}
	if res.UserID == nil || *res.UserID != userID {
		t.Errorf("пользователь не передан: %+v", res.UserID)
	}
	if res.Similarity < 0.9 {
		t.Errorf("похожесть %.3f, ожидалась > 0.9", res.Similarity)
	}
}

// TestMatchVoiceUnknown: чужой голос не должен получать имя.
func TestMatchVoiceUnknown(t *testing.T) {
	repo, _ := voiceRepoFixture(0.5, true)
	svc := NewRecognitionService(repo)

	res := svc.MatchVoice(context.Background(), []float32{0, 1, 0})
	if res.Type != domain.MatchUnknown {
		t.Fatalf("чужой голос не должен совпадать: %+v", res)
	}
}

func TestMatchVoiceRespectsThresholdAndToggle(t *testing.T) {
	// Тот же голос с порогом выше его похожести — не совпадение.
	repo, _ := voiceRepoFixture(0.99, true)
	svc := NewRecognitionService(repo)
	if res := svc.MatchVoice(context.Background(), []float32{0.9, 0.4, 0}); res.Type != domain.MatchUnknown {
		t.Fatalf("порог не применён: %+v", res)
	}

	// Выключенное узнавание — не совпадение даже на точном векторе.
	repo, _ = voiceRepoFixture(0.5, false)
	svc = NewRecognitionService(repo)
	if res := svc.MatchVoice(context.Background(), []float32{1, 0, 0}); res.Type != domain.MatchUnknown {
		t.Fatalf("выключенное узнавание сработало: %+v", res)
	}
}

// TestMatchVoiceEmptyEmbedding: без вектора сравнивать нечего.
func TestMatchVoiceEmptyEmbedding(t *testing.T) {
	repo, _ := voiceRepoFixture(0.5, true)
	svc := NewRecognitionService(repo)
	if res := svc.MatchVoice(context.Background(), nil); res.Type != domain.MatchUnknown {
		t.Fatalf("пустой вектор дал совпадение: %+v", res)
	}
}
