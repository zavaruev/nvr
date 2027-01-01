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
func (r *voiceTestRepo) ListVoices(_ context.Context, withDisabled bool, faceID *uuid.UUID) ([]domain.VoicePrint, error) {
	// Стаб ведёт себя как настоящий репозиторий: без withDisabled
	// выключенные эталоны не отдаются, фильтр по face_id применяется.
	out := make([]domain.VoicePrint, 0, len(r.voices))
	for _, v := range r.voices {
		if !withDisabled && !v.Enabled {
			continue
		}
		if faceID != nil && (v.FaceID == nil || *v.FaceID != *faceID) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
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

// voiceSvcFor собирает сервис из произвольных эталонов: общая точка для
// тестов группировки, где состав справочника задаёт сам тест.
func voiceSvcFor(voices []domain.VoicePrint, emb map[string][]float32) *RecognitionService {
	repo := &voiceTestRepo{
		settings: &domain.RecognitionSettings{
			Voices: domain.VoiceRecognitionSettings{Enabled: true, Threshold: 0.5},
		},
		voices: voices,
		emb:    emb,
	}
	return NewRecognitionService(repo)
}

// TestMatchVoiceCentroidBeatsOutlier: два эталона одного человека по
// отдельности хуже чужого одиночного эталона, но их центроид совпадает с
// пробой точно. Победа по максимуму косинуса ушла бы чужому, а сравнение
// с центроидом группы возвращает своего.
func TestMatchVoiceCentroidBeatsOutlier(t *testing.T) {
	faceID := uuid.New()
	a1, a2, b := uuid.New(), uuid.New(), uuid.New()
	svc := voiceSvcFor([]domain.VoicePrint{
		{ID: a1, Name: "alpha first", FaceID: &faceID, FaceName: "Alpha", Enabled: true},
		{ID: a2, Name: "alpha second", FaceID: &faceID, FaceName: "Alpha", Enabled: true},
		{ID: b, Name: "beta", Enabled: true},
	}, map[string][]float32{
		a1.String(): {1, 0.6, 0},
		a2.String(): {1, -0.6, 0},
		// Косинус с пробой (1,0,0) — 0.9: больше, чем у каждого эталона
		// Alpha по отдельности (0.857), но меньше центроида Alpha (1.0).
		b.String(): {0.9, 0.43589, 0},
	})

	res := svc.MatchVoice(context.Background(), []float32{1, 0, 0})
	if res.Type != domain.MatchKnown {
		t.Fatalf("ожидалось совпадение, получено %+v", res)
	}
	if res.ID != faceID {
		t.Errorf("ID %s, ожидался face_id группы %s", res.ID, faceID)
	}
	if res.Name != "Alpha" {
		t.Errorf("имя %q, ожидалось имя лица Alpha", res.Name)
	}
	if res.Similarity < 0.99 {
		t.Errorf("похожесть центроида %.3f, ожидалась > 0.99", res.Similarity)
	}
}

// TestMatchVoiceGroupsByFaceID: эталоны с разными именами, но одним face_id —
// один человек. В результат идут face_id, имя первого эталона (face_name не
// задан) и первый непустой пользователь группы.
func TestMatchVoiceGroupsByFaceID(t *testing.T) {
	faceID := uuid.New()
	userID := uuid.New()
	e1, e2 := uuid.New(), uuid.New()
	svc := voiceSvcFor([]domain.VoicePrint{
		{ID: e1, Name: "first name", FaceID: &faceID, Enabled: true},
		{ID: e2, Name: "second name", FaceID: &faceID, UserID: &userID, UserName: "owner", Enabled: true},
	}, map[string][]float32{
		e1.String(): {1, 0.1, 0},
		e2.String(): {1, -0.1, 0},
	})

	res := svc.MatchVoice(context.Background(), []float32{1, 0, 0})
	if res.Type != domain.MatchKnown {
		t.Fatalf("ожидалось совпадение, получено %+v", res)
	}
	if res.ID != faceID {
		t.Errorf("ID %s, ожидался face_id группы %s", res.ID, faceID)
	}
	if res.Name != "first name" {
		t.Errorf("имя %q, ожидалось имя первого эталона группы", res.Name)
	}
	if res.UserID == nil || *res.UserID != userID || res.UserName != "owner" {
		t.Errorf("пользователь группы не передан: %+v", res)
	}
}

// TestMatchVoiceGroupsByUserID: без face_id группа строится по пользователю,
// и ID результата — идентификатор пользователя, а не эталона.
func TestMatchVoiceGroupsByUserID(t *testing.T) {
	userID := uuid.New()
	e1, e2 := uuid.New(), uuid.New()
	svc := voiceSvcFor([]domain.VoicePrint{
		{ID: e1, Name: "one", UserID: &userID, Enabled: true},
		{ID: e2, Name: "two", UserID: &userID, Enabled: true},
	}, map[string][]float32{
		e1.String(): {1, 0.6, 0},
		e2.String(): {1, -0.6, 0},
	})

	res := svc.MatchVoice(context.Background(), []float32{1, 0, 0})
	if res.Type != domain.MatchKnown {
		t.Fatalf("ожидалось совпадение, получено %+v", res)
	}
	if res.ID != userID {
		t.Errorf("ID %s, ожидался user_id группы %s", res.ID, userID)
	}
	if res.Name != "one" {
		t.Errorf("имя %q, ожидалось имя первого эталона группы", res.Name)
	}
}

// TestMatchVoiceSkipsForeignDimension: эталон другой размерности в центроид
// не попадает — векторы разных моделей несравнимы, и усреднять их нельзя.
func TestMatchVoiceSkipsForeignDimension(t *testing.T) {
	faceID := uuid.New()
	e1, e2 := uuid.New(), uuid.New()
	svc := voiceSvcFor([]domain.VoicePrint{
		{ID: e1, Name: "wrong dim", FaceID: &faceID, FaceName: "Person", Enabled: true},
		{ID: e2, Name: "right dim", FaceID: &faceID, FaceName: "Person", Enabled: true},
	}, map[string][]float32{
		e1.String(): {1, 0},
		e2.String(): {0, 1, 0},
	})

	res := svc.MatchVoice(context.Background(), []float32{0, 1, 0})
	if res.Type != domain.MatchKnown || res.ID != faceID {
		t.Fatalf("ожидалось совпадение по группе с эталоном нужной размерности: %+v", res)
	}
	if res.Similarity < 0.99 {
		t.Errorf("похожесть %.3f, ожидалась около 1.0", res.Similarity)
	}

	// Только чужая размерность — совпадения быть не должно.
	only := voiceSvcFor([]domain.VoicePrint{
		{ID: e1, Name: "wrong dim", Enabled: true},
	}, map[string][]float32{e1.String(): {1, 0}})
	if res := only.MatchVoice(context.Background(), []float32{1, 0, 0}); res.Type != domain.MatchUnknown {
		t.Fatalf("эталон чужой размерности дал совпадение: %+v", res)
	}
}

// TestMatchVoiceDisabledEtalonExcluded: выключенный оператором эталон в
// сравнение не попадает, даже если его вектор совпадает с пробой точно.
func TestMatchVoiceDisabledEtalonExcluded(t *testing.T) {
	id := uuid.New()
	svc := voiceSvcFor([]domain.VoicePrint{
		{ID: id, Name: "off", Enabled: false},
	}, map[string][]float32{id.String(): {1, 0, 0}})

	if res := svc.MatchVoice(context.Background(), []float32{1, 0, 0}); res.Type != domain.MatchUnknown {
		t.Fatalf("выключенный эталон дал совпадение: %+v", res)
	}
}
