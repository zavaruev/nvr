package handlers

import (
	"bytes"
	"context"
	"encoding/json"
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

// decodeResponse живёт в тестах: production-код не должен держать
// парсер только ради проверок контракта.
func decodeResponse(data []byte) map[string]any {
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

type analyzerStub struct {
	reply domain.FaceAnalyzeReply
	err   error
}

func (s analyzerStub) Analyze(context.Context, []byte) (domain.FaceAnalyzeReply, error) {
	return s.reply, s.err
}

type sampleRepoStub struct {
	face    domain.KnownFace
	byName  *domain.KnownFace
	created []*domain.KnownFace
	cleared []uuid.UUID
}

func (r *sampleRepoStub) GetFace(context.Context, uuid.UUID) (*domain.KnownFace, error) {
	f := r.face
	return &f, nil
}
func (r *sampleRepoStub) GetFaceByName(context.Context, string) (*domain.KnownFace, error) {
	if r.byName == nil {
		return nil, errors.New("not found")
	}
	f := *r.byName
	return &f, nil
}
func (r *sampleRepoStub) CreateFace(_ context.Context, f *domain.KnownFace, _ []float32) error {
	f.ID = uuid.New()
	r.created = append(r.created, f)
	return nil
}
func (r *sampleRepoStub) ListFaces(context.Context, bool) ([]domain.KnownFace, error) {
	return []domain.KnownFace{r.face}, nil
}
func (r *sampleRepoStub) AddFaceSample(context.Context, uuid.UUID, *domain.FaceSample) error {
	return nil
}
func (r *sampleRepoStub) ListFaceSamples(context.Context, uuid.UUID, bool) ([]domain.FaceSample, error) {
	return nil, nil
}
func (r *sampleRepoStub) GetFaceSample(context.Context, uuid.UUID, uuid.UUID) (*domain.FaceSample, error) {
	return nil, errors.New("not found")
}
func (r *sampleRepoStub) DeleteFaceSample(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (r *sampleRepoStub) DeleteAllFaceSamples(_ context.Context, id uuid.UUID) ([]domain.FaceSample, error) {
	r.cleared = append(r.cleared, id)
	return nil, nil
}
func (r *sampleRepoStub) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return nil, nil
}
func (r *sampleRepoStub) SetRepresentativeEmbedding(context.Context, uuid.UUID, []float32) error {
	return nil
}
func (r *sampleRepoStub) EventFaceForSample(context.Context, uuid.UUID) ([]float32, string, error) {
	return nil, "", errors.New("not found")
}

type recogRepoStub struct{}

func (recogRepoStub) FaceEmbeddings(context.Context) (map[string][]float32, error) { return nil, nil }
func (recogRepoStub) FaceSampleEmbeddings(context.Context) (map[string][][]float32, error) {
	return nil, nil
}
func (recogRepoStub) ListFaces(context.Context, bool) ([]domain.KnownFace, error)   { return nil, nil }
func (recogRepoStub) ListPlates(context.Context, bool) ([]domain.KnownPlate, error) { return nil, nil }
func (recogRepoStub) GetRecognitionSettings(context.Context) (*domain.RecognitionSettings, error) {
	return &domain.RecognitionSettings{Faces: domain.FaceRecognitionSettings{
		Enabled: true, Threshold: 0.35,
	}}, nil
}
func (recogRepoStub) VoiceEmbeddings(context.Context) (map[string][]float32, error) {
	return nil, nil
}
func (recogRepoStub) ListVoices(context.Context, bool, *uuid.UUID) ([]domain.VoicePrint, error) {
	return nil, nil
}

func multipartRequest(t *testing.T, target string, fields map[string]string) *http.Request {
	t.Helper()
	body := new(bytes.Buffer)
	w := multipart.NewWriter(body)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	part, err := w.CreateFormFile("file", "frame.jpg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("jpeg-bytes"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func newRouter(token string, h *FaceIntegrationHandler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1/integration/faces", IntegrationFacesRouter(token, h))
	return r
}

func TestTokenIsFailClosed(t *testing.T) {
	r := newRouter("", nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/integration/faces/detect", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("empty token must fail closed, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAnalyzerFailureIsNotAnEmptyFaceList(t *testing.T) {
	h := NewFaceIntegrationHandler(&sampleRepoStub{},
		analyzerStub{err: errors.New("no nats")}, nil, nil)
	r := newRouter("secret", h)
	req := multipartRequest(t, "/api/v1/integration/faces/recognize", nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("analyzer failure must be 503, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "face recognition is not ready") {
		t.Fatalf("the reason must be in the body: %s", w.Body.String())
	}
}

func TestRecognizeReturnsTheContractFields(t *testing.T) {
	reply := domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: []float32{1, 0, 0}, Bbox: [4]int{1, 2, 3, 4},
		DetScore: 0.9, FaceSize: 80, BlurScore: 40, Brightness: 120,
	}}}
	svc := service.NewRecognitionService(recogRepoStub{})
	h := NewFaceIntegrationHandler(&sampleRepoStub{}, analyzerStub{reply: reply}, svc, nil)
	r := newRouter("secret", h)
	req := multipartRequest(t, "/api/v1/integration/faces/recognize",
		map[string]string{"threshold": "0.35"})
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	faces, ok := body["faces"].([]any)
	if !ok || len(faces) != 1 {
		t.Fatalf("expected one face: %s", w.Body.String())
	}
	face := faces[0].(map[string]any)
	for _, field := range []string{"name", "confidence", "det_score", "bbox", "face_size", "similarities", "model_ready"} {
		if _, ok := body[field]; field == "model_ready" && !ok {
			t.Fatalf("missing %s: %s", field, w.Body.String())
		}
		if field != "model_ready" {
			if _, ok := face[field]; !ok {
				t.Fatalf("missing face field %s: %s", field, w.Body.String())
			}
		}
	}
	if face["name"] != "unknown" {
		t.Fatalf("an empty registry must answer unknown, got %v", face["name"])
	}
	if body["model_ready"] != true {
		t.Fatalf("model_ready must be true on a normal empty result: %s", w.Body.String())
	}
}

func goodReply() domain.FaceAnalyzeReply {
	return domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: []float32{1, 0, 0}, Bbox: [4]int{1, 2, 70, 72},
		DetScore: 0.9, FaceSize: 70, BlurScore: 40, Brightness: 120,
	}}}
}

func TestHealthListsPeopleWithBiometrics(t *testing.T) {
	repo := &sampleRepoStub{face: domain.KnownFace{ID: uuid.New(), Name: "Аня", Enabled: true, HasEmbedding: true}}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: goodReply()}, nil, nil)
	r := newRouter("secret", h)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/integration/faces/health", nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	names, _ := body["known_faces"].([]any)
	if len(names) != 1 || names[0] != "Аня" {
		t.Fatalf("known_faces must list the person: %s", w.Body.String())
	}
}

func TestEnrollCreatesThePersonThenAddsSamples(t *testing.T) {
	repo := &sampleRepoStub{}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: goodReply()}, nil, &storageStub{})
	r := newRouter("secret", h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, "/api/v1/integration/faces/enroll",
		1, map[string]string{"name": "Новый"}))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if len(repo.created) != 1 || repo.created[0].Name != "Новый" {
		t.Fatalf("the person must be created by name: %+v", repo.created)
	}
	// Формат совместим с прежним API, который читает identity:
	// accepted — СПИСОК объектов с именем файла, samples — ЧИСЛО.
	body := decodeResponse(w.Body.Bytes())
	acc, ok := body["accepted"].([]any)
	if !ok || len(acc) != 1 {
		t.Fatalf("accepted must be a list of one entry: %s", w.Body.String())
	}
	if file := acc[0].(map[string]any)["file"]; file != "framea.jpg" {
		t.Fatalf("accepted entry must carry the uploaded file name, got %v", file)
	}
	if _, ok := body["samples"].(float64); !ok {
		t.Fatalf("samples must be a number, not a list: %s", w.Body.String())
	}
}

func TestEnrollReusesAnExistingPerson(t *testing.T) {
	existing := domain.KnownFace{ID: uuid.New(), Name: "Аня", Enabled: true}
	repo := &sampleRepoStub{byName: &existing}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: goodReply()}, nil, &storageStub{})
	r := newRouter("secret", h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, filesRequest(t, "/api/v1/integration/faces/enroll",
		1, map[string]string{"name": "аня"}))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if len(repo.created) != 0 {
		t.Fatalf("a second card must not be created: %+v", repo.created)
	}
}

func TestDeleteEnrollmentClearsBiometricsAndKeepsTheCard(t *testing.T) {
	existing := domain.KnownFace{ID: uuid.New(), Name: "Аня", Enabled: true}
	repo := &sampleRepoStub{byName: &existing}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: goodReply()}, nil, nil)
	r := newRouter("secret", h)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/integration/faces/enroll/Аня", nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if len(repo.cleared) != 1 || repo.cleared[0] != existing.ID {
		t.Fatalf("samples must be cleared for the person: %v", repo.cleared)
	}
}

func TestQualityGateRejectsABlurryFrame(t *testing.T) {
	reply := domain.FaceAnalyzeReply{Available: true, Faces: []domain.FaceProbeAnalysis{{
		Embedding: []float32{1, 0, 0}, Bbox: [4]int{1, 2, 41, 42},
		DetScore: 0.9, FaceSize: 40, BlurScore: 5, Brightness: 120,
	}}}
	id := uuid.New()
	repo := &sampleRepoStub{face: domain.KnownFace{ID: id, Name: "Аня", Enabled: true}}
	h := NewFaceIntegrationHandler(repo, analyzerStub{reply: reply}, nil, nil)
	r := newRouter("secret", h)
	target := "/api/v1/integration/faces/" + id.String() + "/samples?dry_run=true"
	req := multipartRequest(t, target, nil)
	req.Header.Set("X-Integration-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	body := decodeResponse(w.Body.Bytes())
	if acc, _ := body["accepted"].([]any); len(acc) != 0 {
		t.Fatalf("a blurry frame must not be accepted: %s", w.Body.String())
	}
	rejected, _ := body["rejected"].([]any)
	if len(rejected) != 1 || !strings.Contains(rejected[0].(map[string]any)["reason"].(string), "quality gate") {
		t.Fatalf("the rejection must name the gate: %s", w.Body.String())
	}
}
