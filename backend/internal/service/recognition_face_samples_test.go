package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

type faceSampleRepoStub struct {
	faces   []domain.KnownFace
	legacy  map[string][]float32
	samples map[string][][]float32
}

func (s *faceSampleRepoStub) FaceEmbeddings(context.Context) (map[string][]float32, error) {
	return s.legacy, nil
}
func (s *faceSampleRepoStub) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return s.samples, nil
}
func (s *faceSampleRepoStub) ListFaces(context.Context, bool) ([]domain.KnownFace, error) {
	return s.faces, nil
}
func (s *faceSampleRepoStub) ListPlates(context.Context, bool) ([]domain.KnownPlate, error) {
	return nil, nil
}
func (s *faceSampleRepoStub) GetRecognitionSettings(context.Context) (*domain.RecognitionSettings, error) {
	return &domain.RecognitionSettings{Faces: domain.FaceRecognitionSettings{
		Enabled: true, Threshold: 0.5,
	}}, nil
}
func (s *faceSampleRepoStub) VoiceEmbeddings(context.Context) (map[string][]float32, error) {
	return nil, nil
}
func (s *faceSampleRepoStub) ListVoices(context.Context, bool, *uuid.UUID) ([]domain.VoicePrint, error) {
	return nil, nil
}

func TestMatchFaceUsesTheBestSample(t *testing.T) {
	id := uuid.New()
	repo := &faceSampleRepoStub{
		faces:   []domain.KnownFace{{ID: id, Name: "Аня", Enabled: true}},
		legacy:  map[string][]float32{id.String(): {1, 0, 0}},
		samples: map[string][][]float32{id.String(): {{0, 1, 0}, {0, 0, 1}}},
	}
	svc := NewRecognitionService(repo)

	// Первый сэмпл и старый вектор не совпадают с запросом; второй даёт 1.0.
	got := svc.MatchFace(context.Background(), []float32{0, 0, 1})
	if got.Type != domain.MatchKnown || got.Name != "Аня" {
		t.Fatalf("expected the best sample to win, got %+v", got)
	}
}

func TestMatchFaceSkipsADifferentDimension(t *testing.T) {
	id := uuid.New()
	repo := &faceSampleRepoStub{
		faces:   []domain.KnownFace{{ID: id, Name: "Аня", Enabled: true}},
		samples: map[string][][]float32{id.String(): {{1, 0}}},
	}
	svc := NewRecognitionService(repo)

	got := svc.MatchFace(context.Background(), []float32{0, 0, 1})
	if got.Type != domain.MatchUnknown {
		t.Fatalf("a vector of another model must not match, got %+v", got)
	}
}

// Человек с нулевой или отрицательной близостью обязан остаться в списке.
// Раньше ключ создавался только при значении больше нуля, и он молча
// пропадал из similarities — выглядело так, будто его нет в справочнике.
func TestMatchScoresListsEveryoneEvenWithNonPositiveSimilarity(t *testing.T) {
	id := uuid.New()
	repo := &faceSampleRepoStub{
		faces:   []domain.KnownFace{{ID: id, Name: "Аня", Enabled: true}},
		samples: map[string][][]float32{id.String(): {{1, 0, 0}}},
	}
	svc := NewRecognitionService(repo)

	scores := svc.MatchFaceScores([]float32{0, 1, 0})
	score, ok := scores["Аня"]
	if !ok {
		t.Fatalf("a known person is missing from similarities: %v", scores)
	}
	if score != 0 {
		t.Fatalf("expected an orthogonal score of 0, got %v", score)
	}
}

// refreshFaces, который прочитал БД ДО записи нового сэмпла, не должен
// отметить кэш свежим ПОСЛЕ инвалидации: иначе новый кадр невидим 30 с.
// Гонка воспроизводится детерминированно: заглушка вызывает InvalidateFaces
// прямо во время чтения.
type racingRepo struct {
	faceSampleRepoStub
	svc   *RecognitionService
	calls int
}

func (r *racingRepo) FaceEmbeddings(context.Context) (map[string][]float32, error) {
	r.calls++
	return nil, nil
}

func (r *racingRepo) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	if r.svc != nil {
		r.svc.InvalidateFaces()
		r.svc = nil // один раз: дальше читаем спокойно
	}
	return nil, nil
}

func TestARefreshThatRacedAnInvalidationIsNotMarkedFresh(t *testing.T) {
	repo := &racingRepo{}
	svc := NewRecognitionService(repo)
	repo.svc = svc

	svc.MatchFace(context.Background(), []float32{1, 0, 0}) // первый refresh, во время него инвалидация
	svc.MatchFace(context.Background(), []float32{1, 0, 0}) // должен перечитать БД

	if repo.calls < 2 {
		t.Fatalf("a refresh racing an invalidation must not mark the cache fresh; reads=%d", repo.calls)
	}
}

func TestInvalidateFacesMakesANewSampleVisibleImmediately(t *testing.T) {
	id := uuid.New()
	repo := &faceSampleRepoStub{
		faces:   []domain.KnownFace{{ID: id, Name: "Аня", Enabled: true}},
		samples: map[string][][]float32{id.String(): {{1, 0, 0}}},
	}
	svc := NewRecognitionService(repo)

	if got := svc.MatchFace(context.Background(), []float32{1, 0, 0}); got.Name != "Аня" {
		t.Fatalf("first sample should match: %+v", got)
	}

	repo.samples[id.String()] = [][]float32{{0, 1, 0}}
	svc.InvalidateFaces()
	if got := svc.MatchFace(context.Background(), []float32{0, 1, 0}); got.Name != "Аня" {
		t.Fatalf("new sample must be visible right after invalidation: %+v", got)
	}
}
