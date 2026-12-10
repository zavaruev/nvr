package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// stubVoiceRepo -- галерея в памяти для проверки сравнения без базы.
type stubVoiceRepo struct {
	faces   []domain.KnownFace
	samples map[string][][]float32
}

func (s *stubVoiceRepo) VoiceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return s.samples, nil
}

func (s *stubVoiceRepo) ListFaces(context.Context, bool) ([]domain.KnownFace, error) {
	return s.faces, nil
}

func newVoiceFixture(threshold float64) (*VoiceService, *stubVoiceRepo, uuid.UUID) {
	id := uuid.New()
	repo := &stubVoiceRepo{
		faces: []domain.KnownFace{{ID: id, Name: "Alexander", Enabled: true}},
		samples: map[string][][]float32{
			id.String(): {{1, 0, 0}},
		},
	}
	return NewVoiceService(repo, threshold), repo, id
}

func TestMatchVoiceFindsTheClosestPerson(t *testing.T) {
	svc, _, id := newVoiceFixture(0.4)

	res := svc.MatchVoice(context.Background(), []float32{0.95, 0.05, 0})
	if res.Type != domain.MatchKnown || res.ID != id || res.Name != "Alexander" {
		t.Fatalf("ожидали Alexander, получили %+v", res)
	}
}

func TestMatchVoiceRefusesToGuessBelowThreshold(t *testing.T) {
	svc, _, _ := newVoiceFixture(0.4)

	// Ортогональный вектор: косинус 0, имени быть не должно.
	res := svc.MatchVoice(context.Background(), []float32{0, 1, 0})
	if res.Type != domain.MatchUnknown || res.Name != "" {
		t.Fatalf("ниже порога должно быть unknown, получили %+v", res)
	}
}

func TestMatchVoiceMarksBlockedPerson(t *testing.T) {
	svc, repo, _ := newVoiceFixture(0.4)
	repo.faces[0].IsBlocked = true
	svc.Invalidate()

	res := svc.MatchVoice(context.Background(), []float32{1, 0, 0})
	if res.Type != domain.MatchBlocked {
		t.Fatalf("заблокированный человек должен давать MatchBlocked, получили %+v", res)
	}
}

func TestInvalidateSeesNewSampleImmediately(t *testing.T) {
	svc, repo, id := newVoiceFixture(0.4)
	// Первое сравнение прогревает кэш.
	if res := svc.MatchVoice(context.Background(), []float32{0, 1, 0}); res.Type != domain.MatchUnknown {
		t.Fatalf("до добавления сэмпла ожидали unknown, получили %+v", res)
	}
	repo.samples[id.String()] = append(repo.samples[id.String()], []float32{0, 1, 0})
	svc.Invalidate()

	if res := svc.MatchVoice(context.Background(), []float32{0, 1, 0}); res.Name != "Alexander" {
		t.Fatalf("после инвалидации новый сэмпл должен участвовать, получили %+v", res)
	}
}

func TestMatchScoresKeepsEveryPerson(t *testing.T) {
	svc, _, _ := newVoiceFixture(0.4)
	scores := svc.MatchScores([]float32{1, 0, 0})
	if _, ok := scores["Alexander"]; !ok {
		t.Fatalf("имя должно быть в ответе даже при нуле: %v", scores)
	}
}
