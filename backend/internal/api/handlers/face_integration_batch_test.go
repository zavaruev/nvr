package handlers

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

// batchRepo stores samples in memory AND implements the service repository,
// so a write through the handler is visible to MatchFaceScores only after
// InvalidateFaces is called — exactly the production relationship.
type batchRepo struct {
	face       domain.KnownFace
	target     *domain.KnownFace
	known      []domain.KnownFace
	samples    []domain.FaceSample
	embeddings map[string][][]float32
}

func (r *batchRepo) GetFaceByName(context.Context, string) (*domain.KnownFace, error) {
	f := r.face
	return &f, nil
}
func (r *batchRepo) CreateFace(context.Context, *domain.KnownFace, []float32) error { return nil }

func (r *batchRepo) GetFace(context.Context, uuid.UUID) (*domain.KnownFace, error) {
	if r.target != nil {
		f := *r.target
		return &f, nil
	}
	f := r.face
	return &f, nil
}
func (r *batchRepo) AddFaceSample(_ context.Context, faceID uuid.UUID, s *domain.FaceSample) error {
	s.ID = uuid.New()
	s.FaceID = faceID
	r.samples = append(r.samples, *s)
	r.embeddings[faceID.String()] = append(r.embeddings[faceID.String()], s.Embedding)
	return nil
}
func (r *batchRepo) ListFaceSamples(context.Context, uuid.UUID, bool) ([]domain.FaceSample, error) {
	return r.samples, nil
}
func (r *batchRepo) GetFaceSample(context.Context, uuid.UUID, uuid.UUID) (*domain.FaceSample, error) {
	return nil, errors.New("not found")
}
func (r *batchRepo) DeleteFaceSample(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (r *batchRepo) DeleteAllFaceSamples(context.Context, uuid.UUID) ([]domain.FaceSample, error) {
	removed := r.samples
	r.samples = nil
	r.embeddings = map[string][][]float32{}
	return removed, nil
}
func (r *batchRepo) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return r.embeddings, nil
}
func (r *batchRepo) SetRepresentativeEmbedding(context.Context, uuid.UUID, []float32) error {
	return nil
}
func (r *batchRepo) EventFaceForSample(context.Context, uuid.UUID) ([]float32, string, error) {
	return nil, "", errors.New("not found")
}
func (r *batchRepo) FaceEmbeddings(context.Context) (map[string][]float32, error) { return nil, nil }
func (r *batchRepo) ListFaces(context.Context, bool) ([]domain.KnownFace, error) {
	if len(r.known) > 0 {
		return r.known, nil
	}
	return []domain.KnownFace{r.face}, nil
}
func (r *batchRepo) ListPlates(context.Context, bool) ([]domain.KnownPlate, error) { return nil, nil }
func (r *batchRepo) GetRecognitionSettings(context.Context) (*domain.RecognitionSettings, error) {
	return &domain.RecognitionSettings{Faces: domain.FaceRecognitionSettings{Enabled: true, Threshold: 0.35}}, nil
}
func (r *batchRepo) VoiceEmbeddings(context.Context) (map[string][]float32, error) {
	return nil, nil
}
func (r *batchRepo) ListVoices(context.Context, bool, *uuid.UUID) ([]domain.VoicePrint, error) {
	return nil, nil
}

type storageStub struct {
	deleted []string
}

func (*storageStub) SaveReferencePhoto(_ context.Context, _ string, id uuid.UUID, _ []byte) (string, error) {
	return "local:/tmp/" + id.String() + ".jpg", nil
}
func (*storageStub) ReadStoredFile(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("not found")
}
func (s *storageStub) DeleteStoredFile(_ context.Context, path string) error {
	s.deleted = append(s.deleted, path)
	return nil
}

func filesRequest(t *testing.T, target string, count int, fields map[string]string) *http.Request {
	t.Helper()
	body := new(bytes.Buffer)
	w := multipart.NewWriter(body)
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	for i := 0; i < count; i++ {
		part, err := w.CreateFormFile("files", "frame"+string(rune('a'+i))+".jpg")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte("jpeg-bytes"))
	}
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("X-Integration-Token", "secret")
	return req
}

func newBatchRouter(h *FaceIntegrationHandler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1/integration/faces", IntegrationFacesRouter("secret", h))
	return r
}

// seqAnalyzer отдаёт ответы по очереди: разные кадры одного запроса должны
// получать разные векторы, иначе тест не отличит дедуп от «всё одинаково».
type seqAnalyzer struct {
	replies []domain.FaceAnalyzeReply
	i       int
}

func (s *seqAnalyzer) Analyze(context.Context, []byte) (domain.FaceAnalyzeReply, error) {
	r := s.replies[s.i]
	if s.i < len(s.replies)-1 {
		s.i++
	}
	return r, nil
}

func probeReply(emb ...float32) domain.FaceAnalyzeReply {
	return domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: emb, Bbox: [4]int{1, 2, 70, 72},
		DetScore: 0.9, FaceSize: 70, BlurScore: 40, Brightness: 120,
	}}}
}

// Два РАЗНЫХ кадра одного запроса должны оба попасть в датасет. Раньше
// второй отбрасывался как дубликат: после приёма первого сравнение шло
// и с ним самим (косинус 1.0 >= 0.98).
func TestTwoDistinctFramesInOneBatchAreBothAccepted(t *testing.T) {
	id := uuid.New()
	repo := &batchRepo{
		face:       domain.KnownFace{ID: id, Name: "Аня", Enabled: true},
		embeddings: map[string][][]float32{},
	}
	analyzer := &seqAnalyzer{replies: []domain.FaceAnalyzeReply{
		probeReply(1, 0, 0), probeReply(0, 1, 0),
	}}
	h := NewFaceIntegrationHandler(repo, analyzer, nil, &storageStub{})
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 2, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if acc, _ := body["accepted"].([]any); len(acc) != 2 {
		t.Fatalf("both distinct frames must be accepted: %s", w.Body.String())
	}
	if len(repo.samples) != 2 {
		t.Fatalf("expected two stored samples, got %d", len(repo.samples))
	}
}

// Заменённые сэмплы уходят не только из базы, но и с диска: иначе снимки
// копятся годами и их уже не видно ни в одной карточке.
func TestReplaceDeletesTheOldSampleFiles(t *testing.T) {
	id := uuid.New()
	repo := &batchRepo{
		face: domain.KnownFace{ID: id, Name: "Аня", Enabled: true},
		samples: []domain.FaceSample{{
			ID: uuid.New(), FaceID: id,
			PhotoPath: "local:/old.jpg", ThumbPath: "local:/old_thumb.jpg",
		}},
		embeddings: map[string][][]float32{},
	}
	st := &storageStub{}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: probeReply(1, 0, 0)}, nil, st)
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples?replace=true"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 1, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	joined := strings.Join(st.deleted, ",")
	if !strings.Contains(joined, "old.jpg") || !strings.Contains(joined, "old_thumb.jpg") {
		t.Fatalf("old sample files must be deleted, deleted=%v", st.deleted)
	}
}

// Полная галерея не должна навсегда блокировать replace: лимит считается
// без кадров, которые replace всё равно удалит.
func TestReplaceCanRebuildAFullGallery(t *testing.T) {
	t.Setenv("FACE_MAX_SAMPLES", "2")
	id := uuid.New()
	repo := &batchRepo{
		face: domain.KnownFace{ID: id, Name: "Аня", Enabled: true},
		samples: []domain.FaceSample{
			{ID: uuid.New(), FaceID: id, Embedding: []float32{1, 0, 0}},
			{ID: uuid.New(), FaceID: id, Embedding: []float32{0, 1, 0}},
		},
		embeddings: map[string][][]float32{},
	}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: probeReply(0, 0, 1)}, nil, &storageStub{})
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples?replace=true"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 1, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if acc, _ := body["accepted"].([]any); len(acc) != 1 {
		t.Fatalf("a full gallery must still be replaceable: %s", w.Body.String())
	}
}

func TestReplaceDoesNotEraseTheGalleryWhenTheAnalyzerFails(t *testing.T) {
	id := uuid.New()
	repo := &batchRepo{
		face:       domain.KnownFace{ID: id, Name: "Аня", Enabled: true},
		samples:    []domain.FaceSample{{ID: uuid.New(), FaceID: id, PhotoPath: "local:/old.jpg"}},
		embeddings: map[string][][]float32{id.String(): {{1, 0, 0}}},
	}
	h := NewFaceIntegrationHandler(repo, analyzerStub{err: errors.New("no nats")}, nil, nil)
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples?replace=true"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 1, nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if len(repo.samples) != 1 {
		t.Fatalf("replace must not delete before validation, gallery now has %d samples", len(repo.samples))
	}
}

func TestADuplicateInTheSameBatchIsRejectedAfterTheFirstWrite(t *testing.T) {
	id := uuid.New()
	repo := &batchRepo{
		face:       domain.KnownFace{ID: id, Name: "Аня", Enabled: true},
		embeddings: map[string][][]float32{},
	}
	svc := service.NewRecognitionService(repo)
	reply := domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: []float32{1, 0, 0}, Bbox: [4]int{1, 2, 70, 72},
		DetScore: 0.9, FaceSize: 70, BlurScore: 40, Brightness: 120,
	}}}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: reply}, svc, &storageStub{})
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 2, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if acc, _ := body["accepted"].([]any); len(acc) != 1 {
		t.Fatalf("the second identical frame must be refused: %s", w.Body.String())
	}
	if len(repo.samples) != 1 {
		t.Fatalf("expected one stored sample, got %d", len(repo.samples))
	}
}

func TestAnotherPersonsFaceIsRefusedAtTheMeasuredLimit(t *testing.T) {
	id := uuid.New()
	otherID := uuid.New()
	targetFace := domain.KnownFace{ID: id, Name: "Аня", Enabled: true}
	repo := &batchRepo{
		face:   targetFace,
		target: &targetFace,
		known: []domain.KnownFace{targetFace,
			{ID: otherID, Name: "Другой", Enabled: true}},
		embeddings: map[string][][]float32{
			id.String():      {{1, 0, 0}},
			otherID.String(): {{0, 1, 0}},
		},
	}
	svc := service.NewRecognitionService(repo)
	svc.InvalidateFaces()
	// Анализатор вернул вектор ДРУГОГО человека при попытке записать Аню.
	reply := domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: []float32{0, 1, 0}, Bbox: [4]int{1, 2, 70, 72},
		DetScore: 0.9, FaceSize: 70, BlurScore: 40, Brightness: 120,
	}}}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: reply}, svc, nil)
	r := newBatchRouter(h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, target, 1, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if acc, _ := body["accepted"].([]any); len(acc) != 0 {
		t.Fatalf("a face closer to another person must not be enrolled: %s", w.Body.String())
	}
	rejected, _ := body["rejected"].([]any)
	if len(rejected) == 0 || !strings.Contains(rejected[0].(map[string]any)["reason"].(string), "another person") {
		t.Fatalf("the reason must name the other person: %s", w.Body.String())
	}
}

// available=false без ошибки транспорта всё равно означает сбой модели:
// отдавать 200 с пустым списком нельзя, это записало бы «пустую комнату».
func TestAnAvailableFalseReplyIsNotAnEmptyFaceList(t *testing.T) {
	h := NewFaceIntegrationHandler(&sampleRepoStub{},
		analyzerStub{reply: domain.FaceAnalyzeReply{Available: false}},
		service.NewRecognitionService(recogRepoStub{}), nil)
	r := newBatchRouter(h)
	req := multipartRequest(t, "/api/v1/integration/faces/recognize", nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("available=false must be 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEmptyFaceListIsAHealthyAnswer(t *testing.T) {
	h := NewFaceIntegrationHandler(&sampleRepoStub{},
		analyzerStub{reply: domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{}}},
		service.NewRecognitionService(recogRepoStub{}), nil)
	r := newBatchRouter(h)
	req := multipartRequest(t, "/api/v1/integration/faces/recognize", nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("empty frame must be 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if body["model_ready"] != true {
		t.Fatalf("model_ready must be true: %s", w.Body.String())
	}
	faces, _ := body["faces"].([]any)
	if len(faces) != 0 {
		t.Fatalf("expected no faces: %s", w.Body.String())
	}
}
