package handlers

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

// FaceAnalyzer — анализ кадра в детекторе. Интерфейс здесь, а не в nats,
// чтобы обработчик можно было проверить без NATS и без модели.
type FaceAnalyzer interface {
	Analyze(ctx context.Context, jpeg []byte) (domain.FaceAnalyzeReply, error)
}

// faceSampleRepo — только те методы справочника, которые нужны интеграции.
// Узкий интерфейс позволяет тестировать приёмку сэмплов на заглушке,
// не поднимая PostgreSQL.
type faceSampleRepo interface {
	GetFace(ctx context.Context, id uuid.UUID) (*domain.KnownFace, error)
	GetFaceByName(ctx context.Context, name string) (*domain.KnownFace, error)
	CreateFace(ctx context.Context, f *domain.KnownFace, embedding []float32) error
	ListFaces(ctx context.Context, withDisabled bool) ([]domain.KnownFace, error)
	AddFaceSample(ctx context.Context, faceID uuid.UUID, s *domain.FaceSample) error
	ListFaceSamples(ctx context.Context, faceID uuid.UUID, withEmbedding bool) ([]domain.FaceSample, error)
	GetFaceSample(ctx context.Context, faceID, id uuid.UUID) (*domain.FaceSample, error)
	DeleteFaceSample(ctx context.Context, faceID, id uuid.UUID) error
	DeleteAllFaceSamples(ctx context.Context, faceID uuid.UUID) ([]domain.FaceSample, error)
	FaceSampleEmbeddings(ctx context.Context) (map[string][][]float32, error)
	SetRepresentativeEmbedding(ctx context.Context, faceID uuid.UUID, emb []float32) error
	EventFaceForSample(ctx context.Context, eventID uuid.UUID) ([]float32, string, error)
}

// referenceStorage — сохранение и чтение эталонных кадров.
type referenceStorage interface {
	SaveReferencePhoto(ctx context.Context, kind string, id uuid.UUID, data []byte) (string, error)
	ReadStoredFile(ctx context.Context, storedPath string) ([]byte, int64, error)
	DeleteStoredFile(ctx context.Context, storedPath string) error
}

// FaceIntegrationHandler отдаёт распознавание и датасет тем сервисам,
// которые раньше ходили на face-recognition:8090.
type FaceIntegrationHandler struct {
	repo      faceSampleRepo
	analyzer  FaceAnalyzer
	recognize *service.RecognitionService
	storage   referenceStorage

	detScore   float64
	minSize    int
	blurMin    float64
	brightMin  float64
	brightMax  float64
	dedupCos   float64
	crossLimit float64
	maxSamples int
	threshold  float64
}

func NewFaceIntegrationHandler(repo faceSampleRepo, analyzer FaceAnalyzer,
	recognize *service.RecognitionService, storage referenceStorage) *FaceIntegrationHandler {
	h := &FaceIntegrationHandler{
		repo: repo, analyzer: analyzer, recognize: recognize, storage: storage,
		detScore:   integrationEnvFloat("FACE_DET_SCORE", 0.6),
		minSize:    integrationEnvInt("FACE_MIN_SIZE", 60),
		blurMin:    integrationEnvFloat("FACE_BLUR_MIN", 20),
		brightMin:  integrationEnvFloat("FACE_BRIGHT_MIN", 30),
		brightMax:  integrationEnvFloat("FACE_BRIGHT_MAX", 235),
		dedupCos:   integrationEnvFloat("FACE_DEDUP_COSINE", 0.98),
		crossLimit: integrationEnvFloat("FACE_CROSS_MATCH_LIMIT", 0.6),
		maxSamples: integrationEnvInt("FACE_MAX_SAMPLES", 24),
		threshold:  integrationEnvFloat("FACE_RECOGNIZE_THRESHOLD", 0.35),
	}
	return h
}

func integrationEnvFloat(name string, def float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

func integrationEnvInt(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

// analyzeFrame — общий вход для /detect и /recognize.
//
// Ошибка анализатора отдаётся как 503, а не как пустой список: пустой
// список означает «в кадре никого нет», и вызвавший сервис вправе по нему
// решать, что игнорировать. Сбой модели так решение принимать нельзя.
func (h *FaceIntegrationHandler) analyzeFrame(w http.ResponseWriter, r *http.Request) (domain.FaceAnalyzeReply, bool) {
	if h.analyzer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "face recognition is not ready"})
		return domain.FaceAnalyzeReply{}, false
	}
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart: " + err.Error()})
		return domain.FaceAnalyzeReply{}, false
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file is required"})
		return domain.FaceAnalyzeReply{}, false
	}
	defer file.Close()
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(file); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot read file"})
		return domain.FaceAnalyzeReply{}, false
	}
	reply, err := h.analyzer.Analyze(r.Context(), raw.Bytes())
	if err != nil {
		log.Warn().Err(err).Msg("интеграция лиц: анализатор недоступен")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "face recognition is not ready"})
		return domain.FaceAnalyzeReply{}, false
	}
	// Ответ может прийти без ошибки, но с available=false: тогда это тот же
	// сбой модели, и отдавать 200 с пустым списком нельзя.
	if !reply.Available {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "face recognition is not ready"})
		return domain.FaceAnalyzeReply{}, false
	}
	return reply, true
}

// Detect — только детекция без сопоставления со справочником.
func (h *FaceIntegrationHandler) Detect(w http.ResponseWriter, r *http.Request) {
	reply, ok := h.analyzeFrame(w, r)
	if !ok {
		return
	}
	minDet := h.detScore
	if raw := strings.TrimSpace(r.FormValue("min_det_score")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			minDet = v
		}
	}
	minSize := h.minSize
	if raw := strings.TrimSpace(r.FormValue("min_face_size")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			minSize = v
		}
	}
	accepted := make([]map[string]any, 0, len(reply.Faces))
	rejected := 0
	for _, f := range reply.Faces {
		if f.DetScore < minDet || f.FaceSize < minSize {
			rejected++
			continue
		}
		accepted = append(accepted, map[string]any{
			"bbox": f.Bbox, "det_score": f.DetScore, "face_size": f.FaceSize,
			"blur_score": f.BlurScore, "brightness": f.Brightness,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"faces": accepted, "total_detected": len(reply.Faces), "rejected": rejected,
		"min_det_score": minDet, "min_face_size": minSize, "model_ready": true,
	})
}

// Recognize — полный контракт нашего старого /recognize: имена, уверенность,
// все попарные closeness и рамки. Потребители меняют только URL.
func (h *FaceIntegrationHandler) Recognize(w http.ResponseWriter, r *http.Request) {
	reply, ok := h.analyzeFrame(w, r)
	if !ok {
		return
	}
	threshold := h.threshold
	if raw := strings.TrimSpace(r.FormValue("threshold")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			threshold = v
		}
	}
	minDet := h.detScore
	if raw := strings.TrimSpace(r.FormValue("min_det_score")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			minDet = v
		}
	}
	minSize := h.minSize
	if raw := strings.TrimSpace(r.FormValue("min_face_size")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			minSize = v
		}
	}
	faces := make([]map[string]any, 0, len(reply.Faces))
	rejected := 0
	for _, f := range reply.Faces {
		if f.DetScore < minDet || f.FaceSize < minSize {
			rejected++
			continue
		}
		scores := map[string]float64{}
		bestName, best := "unknown", 0.0
		if h.recognize != nil {
			scores = h.recognize.MatchFaceScores(f.Embedding)
			for name, score := range scores {
				if score > best {
					best, bestName = score, name
				}
			}
		}
		if best < threshold {
			bestName = "unknown"
		}
		faces = append(faces, map[string]any{
			"name": bestName, "confidence": best, "det_score": f.DetScore,
			"bbox": f.Bbox, "face_size": f.FaceSize,
			"blur_score": f.BlurScore, "brightness": f.Brightness,
			"similarities": scores,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"faces": faces, "rejected_low_quality": rejected, "threshold": threshold,
		"model_ready": true, "providers": []string{"insightface:ai.face.analyze"},
	})
}

// ListSamples — карточка датасета: что и с каким качеством добавлено.
func (h *FaceIntegrationHandler) ListSamples(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	samples, err := h.repo.ListFaceSamples(r.Context(), id, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples, "total": len(samples)})
}

// AddSamples — приём кадров в датасет с теми же воротами качества, что
// стояли в face-captures: плохой кадр портит галерею хуже, чем его отсутствие.
func (h *FaceIntegrationHandler) AddSamples(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	face, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "face not found"})
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
		return
	}
	dryRun := strings.EqualFold(r.FormValue("dry_run"), "true") || r.FormValue("dry_run") == "1"
	replace := strings.EqualFold(r.FormValue("replace"), "true") || r.FormValue("replace") == "1"
	source := r.FormValue("source")
	if source == "" {
		source = "enrollment"
	}

	accepted, rejected, status, errMsg := h.ingestSamples(
		r.Context(), *face, formFiles(r), source, replace, dryRun)
	if status != 0 {
		writeJSON(w, status, map[string]string{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, h.samplesResponse(*face, accepted, rejected, replace, dryRun))
}

// acceptedSample — принятый кадр в ответе.
//
// Поля повторяют прежний API распознавания: identity читает у принятых
// записей имя файла ("file") и общий счётчик ("samples"). Вектор сюда НЕ
// попадает: это биометрия, и ей незачем возвращаться по сети в открытом виде.
type acceptedSample struct {
	File       string  `json:"file"`
	SampleID   string  `json:"sample_id"`
	DetScore   float64 `json:"det_score"`
	FaceSize   int     `json:"face_size"`
	BlurScore  float64 `json:"blur_score"`
	Brightness float64 `json:"brightness"`
}

// samplesResponse собирает ответ в формате, совместимом с прежним API:
// "accepted" — список объектов (не число!), "samples" — итоговый размер
// галереи (не список). Перепутать их означает TypeError у identity.
func (h *FaceIntegrationHandler) samplesResponse(face domain.KnownFace,
	accepted []domain.FaceSample, rejected []map[string]string, replace, dryRun bool) map[string]any {

	out := make([]acceptedSample, 0, len(accepted))
	for _, s := range accepted {
		out = append(out, acceptedSample{
			File: s.File, SampleID: s.ID.String(), DetScore: s.DetScore,
			FaceSize: s.FaceSize, BlurScore: s.BlurScore, Brightness: s.Brightness,
		})
	}

	total := len(accepted)
	if replace && !dryRun {
		total = len(accepted)
	} else {
		if existing, err := h.repo.ListFaceSamples(context.Background(), face.ID, false); err == nil {
			total = len(existing) + len(accepted)
		}
	}
	action := "appended"
	switch {
	case dryRun:
		action = "dry-run"
	case replace:
		action = "replaced"
	case len(accepted) == 0:
		action = "duplicate"
	}
	return map[string]any{
		"name": face.Name, "face_id": face.ID, "action": action,
		"accepted": out, "samples": total,
		"rejected": rejected, "max_samples_per_person": h.maxSamples,
		"dry_run": dryRun, "replace": replace,
	}
}

// formFiles собирает кадры запроса под обоими именами.
//
// Оба имени допустимы: enroll шлёт "files", а однокадровый вызов — "file".
// Без второго имени запрос выглядит успешным с нулём сэмплов, и оператор
// видит пустую галерею без ошибки.
func formFiles(r *http.Request) []*multipart.FileHeader {
	out := append([]*multipart.FileHeader{}, r.MultipartForm.File["files"]...)
	return append(out, r.MultipartForm.File["file"]...)
}

// ingestSamples принимает кадры в датасет человека и возвращает результат.
//
// status != 0 означает отказ сервиса (анализатор недоступен, ошибка БД):
// тогда вызывающий отвечает ошибкой, а не пустым успехом.
func (h *FaceIntegrationHandler) ingestSamples(ctx context.Context, face domain.KnownFace,
	files []*multipart.FileHeader, source string, replace, dryRun bool) (
	[]domain.FaceSample, []map[string]string, int, string) {

	existing, err := h.repo.ListFaceSamples(ctx, face.ID, true)
	if err != nil {
		return nil, nil, http.StatusInternalServerError, err.Error()
	}
	// replace удаляет старый датасет только после того, как все новые кадры
	// прошли ворота. Раньше удаление шло первым, и сбой анализатора оставлял
	// человека без галереи — хуже, чем оставить прежнюю.
	//
	// Лимит считается без удаляемых кадров: иначе полная галерея навсегда
	// отказывала бы в replace, и пересобрать её было бы невозможно.
	used := len(existing)
	if replace {
		used = 0
	}
	accepted := make([]domain.FaceSample, 0)
	acceptedVecs := make([][]float32, 0)
	rejected := make([]map[string]string, 0)
	// Внутри одного запроса кэш ещё не видит принятые кадры. Держим их
	// близость локально, иначе два одинаковых файла оба пройдут dedup.
	// Сравниваем только с ПРЕДЫДУЩИМИ кадрами: кадр с самим собой даёт
	// косинус 1.0 и отбрасывал бы любой следующий как дубликат.
	stagedScores := make(map[string]float64)
	var lastEmb []float32

	for _, fh := range files {
		file, err := fh.Open()
		if err != nil {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "cannot read file"})
			continue
		}
		raw := new(bytes.Buffer)
		_, err = raw.ReadFrom(file)
		file.Close()
		if err != nil {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "cannot read file"})
			continue
		}
		if h.analyzer == nil {
			return nil, nil, http.StatusServiceUnavailable, "face recognition is not ready"
		}
		reply, err := h.analyzer.Analyze(ctx, raw.Bytes())
		if err != nil {
			log.Warn().Err(err).Msg("интеграция лиц: анализатор недоступен при enroll")
			return nil, nil, http.StatusServiceUnavailable, "face recognition is not ready"
		}
		if len(reply.Faces) != 1 {
			rejected = append(rejected, map[string]string{"name": fh.Filename,
				"reason": "expected exactly one face, got " + strconv.Itoa(len(reply.Faces))})
			continue
		}
		p := reply.Faces[0]
		if p.DetScore < h.detScore || p.FaceSize < h.minSize ||
			p.BlurScore < h.blurMin || p.Brightness < h.brightMin || p.Brightness > h.brightMax {
			rejected = append(rejected, map[string]string{"name": fh.Filename,
				"reason": "quality gate: det>=" + strconv.FormatFloat(h.detScore, 'f', 2, 64) +
					", size>=" + strconv.Itoa(h.minSize) +
					", blur>=" + strconv.FormatFloat(h.blurMin, 'f', 0, 64) +
					", brightness " + strconv.FormatFloat(h.brightMin, 'f', 0, 64) + ".." +
					strconv.FormatFloat(h.brightMax, 'f', 0, 64)})
			continue
		}
		// Сравниваем с уже принятыми В ЭТОМ запросе ДО проверки дубля:
		// кэш сервиса их ещё не видит (в базу они пишутся в конце).
		for _, v := range acceptedVecs {
			if sim := cosineSim(p.Embedding, v); sim > stagedScores[face.Name] {
				stagedScores[face.Name] = sim
			}
		}
		scores := map[string]float64{}
		if h.recognize != nil {
			scores = h.recognize.MatchFaceScores(p.Embedding)
		}
		for name, score := range stagedScores {
			if score > scores[name] {
				scores[name] = score
			}
		}
		bad := ""
		for name, score := range scores {
			if name != face.Name && score >= h.crossLimit {
				bad = "face is closer to another person: " + name
				break
			}
		}
		if bad != "" {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": bad})
			continue
		}
		if scores[face.Name] >= h.dedupCos {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "duplicate sample"})
			continue
		}
		if used+len(accepted) >= h.maxSamples {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "sample cap reached"})
			continue
		}

		sampleID := uuid.New()
		if dryRun {
			accepted = append(accepted, domain.FaceSample{
				ID: sampleID, FaceID: face.ID, DetScore: p.DetScore, FaceSize: p.FaceSize,
				BlurScore: p.BlurScore, Brightness: p.Brightness, Source: source,
				File: fh.Filename,
			})
			acceptedVecs = append(acceptedVecs, p.Embedding)
			lastEmb = p.Embedding
			continue
		}
		photoPath := ""
		thumbPath := ""
		if h.storage != nil {
			photoPath, err = h.storage.SaveReferencePhoto(ctx, "face_samples", sampleID, raw.Bytes())
			if err != nil {
				rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "save photo failed"})
				continue
			}
			if crop := cropJPEG(raw.Bytes(), p.Bbox); len(crop) > 0 {
				thumbPath, _ = h.storage.SaveReferencePhoto(ctx, "face_samples_thumbs", sampleID, crop)
			}
		}
		// Путь без файла запрещён: строка в базе должна указывать на кадр,
		// который действительно можно показать в карточке.
		if photoPath == "" {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "storage unavailable"})
			continue
		}
		accepted = append(accepted, domain.FaceSample{
			ID: sampleID, FaceID: face.ID, Embedding: p.Embedding, PhotoPath: photoPath,
			ThumbPath: thumbPath, DetScore: p.DetScore, FaceSize: p.FaceSize,
			BlurScore: p.BlurScore, Brightness: p.Brightness, Source: source,
			File: fh.Filename,
		})
		acceptedVecs = append(acceptedVecs, p.Embedding)
		lastEmb = p.Embedding
	}

	if len(accepted) > 0 && !dryRun {
		if replace {
			removed, err := h.repo.DeleteAllFaceSamples(ctx, face.ID)
			if err != nil {
				return nil, nil, http.StatusInternalServerError, err.Error()
			}
			deleteSampleFiles(ctx, h.storage, removed)
		}
		for _, s := range accepted {
			if err := h.repo.AddFaceSample(ctx, face.ID, &s); err != nil {
				return nil, nil, http.StatusInternalServerError, "save sample failed: " + err.Error()
			}
			// Кэш обновляется после каждой записи: иначе следующий кадр
			// того же запроса сравнивается с прежним справочником.
			if h.recognize != nil {
				h.recognize.InvalidateFaces()
			}
		}
		if err := h.repo.SetRepresentativeEmbedding(ctx, face.ID, lastEmb); err != nil {
			log.Warn().Err(err).Msg("интеграция лиц: не удалось обновить репрезентативный вектор")
		}
	}
	return accepted, rejected, 0, ""
}

// Health отвечает потребителям, которым нужно знать, кто в справочнике.
//
// Формат совместим с прежним API распознавания (known_faces), потому что
// демон захвата и identity читают именно его, а не наш новый контракт.
func (h *FaceIntegrationHandler) Health(w http.ResponseWriter, r *http.Request) {
	faces, err := h.repo.ListFaces(r.Context(), false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	samples, err := h.repo.FaceSampleEmbeddings(r.Context())
	if err != nil {
		// Молча ответить «никого нет» нельзя: identity показала бы, что люди
		// не зарегистрированы, хотя справочник просто не прочитался.
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	names := make([]string, 0, len(faces))
	for _, f := range faces {
		// Человек участвует в распознавании, если у него есть хоть один вектор:
		// сэмпл датасета или старый репрезентативный.
		if f.HasEmbedding || len(samples[f.ID.String()]) > 0 {
			names = append(names, f.Name)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"known_faces": names,
		"providers":   []string{"insightface:ai.face.analyze"},
	})
}

// Enroll принимает кадры по ИМЕНИ человека, как прежний /enroll.
//
// Нужен для совместимости: identity присылает имя и файлы, а не UUID.
// Человек создаётся при первом обращении и переиспользуется потом, иначе
// повторная запись голоса или фото плодила бы дубли карточек.
func (h *FaceIntegrationHandler) Enroll(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	replace := strings.EqualFold(r.FormValue("replace"), "true") || r.FormValue("replace") == "1"
	dryRun := strings.EqualFold(r.FormValue("dry_run"), "true") || r.FormValue("dry_run") == "1"

	face, err := h.repo.GetFaceByName(r.Context(), name)
	if err != nil {
		face = &domain.KnownFace{Name: name, Enabled: true}
		if err := h.repo.CreateFace(r.Context(), face, nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	accepted, rejected, status, errMsg := h.ingestSamples(
		r.Context(), *face, formFiles(r), "enrollment", replace, dryRun)
	if status != 0 {
		writeJSON(w, status, map[string]string{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, h.samplesResponse(*face, accepted, rejected, replace, dryRun))
}

// DeleteEnrollment убирает биометрию человека, оставляя карточку.
//
// Прежний API удалял запись галереи целиком. Здесь карточка принадлежит NVR
// (обращение, Telegram, история событий), поэтому удаляются только сэмплы
// и репрезентативный вектор: человек перестаёт распознаваться, но не исчезает.
func (h *FaceIntegrationHandler) DeleteEnrollment(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	face, err := h.repo.GetFaceByName(r.Context(), name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "face not found"})
		return
	}
	removed, err := h.repo.DeleteAllFaceSamples(r.Context(), face.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	deleteSampleFiles(r.Context(), h.storage, removed)
	if err := h.repo.SetRepresentativeEmbedding(r.Context(), face.ID, nil); err != nil {
		log.Warn().Err(err).Msg("интеграция лиц: не удалось очистить репрезентативный вектор")
	}
	if h.recognize != nil {
		h.recognize.InvalidateFaces()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true, "name": face.Name, "face_id": face.ID,
	})
}

// DeleteSample убирает кадр из датасета и сразу обновляет кэш.
func (h *FaceIntegrationHandler) DeleteSample(w http.ResponseWriter, r *http.Request) {
	faceID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	sampleID, err := uuid.Parse(chi.URLParam(r, "sampleID"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sample id"})
		return
	}
	// Файл нужен ДО удаления строки: после него путь уже неоткуда взять.
	sample, _ := h.repo.GetFaceSample(r.Context(), faceID, sampleID)
	if err := h.repo.DeleteFaceSample(r.Context(), faceID, sampleID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sample not found"})
		return
	}
	if sample != nil && h.storage != nil {
		for _, path := range []string{sample.PhotoPath, sample.ThumbPath} {
			if err := h.storage.DeleteStoredFile(r.Context(), path); err != nil {
				log.Warn().Err(err).Str("path", path).Msg("интеграция лиц: не удалось удалить файл сэмпла")
			}
		}
	}
	remaining, err := h.repo.ListFaceSamples(r.Context(), faceID, true)
	if err == nil {
		// Удалили последний кадр — вектор тоже очищается: иначе человек
		// продолжает узнаваться по кадру, которого больше нет.
		var emb []float32
		if len(remaining) > 0 {
			emb = remaining[0].Embedding
		}
		_ = h.repo.SetRepresentativeEmbedding(r.Context(), faceID, emb)
	}
	if h.recognize != nil {
		h.recognize.InvalidateFaces()
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": sampleID.String()})
}

// SamplePhoto отдаёт эталонный кадр по сохранённому пути.
func (h *FaceIntegrationHandler) SamplePhoto(w http.ResponseWriter, r *http.Request) {
	faceID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	sampleID, err := uuid.Parse(chi.URLParam(r, "sampleID"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sample id"})
		return
	}
	s, err := h.repo.GetFaceSample(r.Context(), faceID, sampleID)
	if err != nil || h.storage == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sample not found"})
		return
	}
	path := s.ThumbPath
	if path == "" {
		path = s.PhotoPath
	}
	data, _, err := h.storage.ReadStoredFile(r.Context(), path)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "photo not found"})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// AddSampleFromEvent пополняет датасет кадром, который NVR уже поймал.
func (h *FaceIntegrationHandler) AddSampleFromEvent(w http.ResponseWriter, r *http.Request) {
	faceID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	eventID, err := uuid.Parse(chi.URLParam(r, "eventID"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid event id"})
		return
	}
	face, err := h.repo.GetFace(r.Context(), faceID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "face not found"})
		return
	}
	emb, snapshotPath, err := h.repo.EventFaceForSample(r.Context(), eventID)
	if err != nil || len(emb) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event face not found"})
		return
	}
	scores := map[string]float64{}
	if h.recognize != nil {
		scores = h.recognize.MatchFaceScores(emb)
	}
	for name, score := range scores {
		if name != face.Name && score >= h.crossLimit {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "event face is closer to another person: " + name})
			return
		}
	}
	samples, err := h.repo.ListFaceSamples(r.Context(), faceID, true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(samples) >= h.maxSamples {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "sample cap reached"})
		return
	}
	for _, s := range samples {
		// Косинус, как и везде: сырое скалярное произведение совпадает с ним
		// только для единичных векторов, а вектор из карточки может быть любой.
		if len(s.Embedding) == len(emb) && cosineSim(s.Embedding, emb) >= h.dedupCos {
			writeJSON(w, http.StatusOK, map[string]any{"accepted": 0, "reason": "duplicate sample"})
			return
		}
	}
	sampleID := uuid.New()
	photoPath := ""
	if h.storage != nil {
		if data, _, err := h.storage.ReadStoredFile(r.Context(), snapshotPath); err == nil {
			photoPath, _ = h.storage.SaveReferencePhoto(r.Context(), "face_samples", sampleID, data)
		}
	}
	if photoPath == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event snapshot unavailable"})
		return
	}
	s := domain.FaceSample{ID: sampleID, FaceID: faceID, Embedding: emb,
		PhotoPath: photoPath, Source: "event"}
	if err := h.repo.AddFaceSample(r.Context(), faceID, &s); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := h.repo.SetRepresentativeEmbedding(r.Context(), faceID, emb); err != nil {
		log.Warn().Err(err).Msg("интеграция лиц: не удалось обновить репрезентативный вектор")
	}
	if h.recognize != nil {
		h.recognize.InvalidateFaces()
	}
	writeJSON(w, http.StatusCreated, map[string]any{"accepted": 1, "sample": s})
}

// deleteSampleFiles убирает с диска снимки удалённых сэмплов.
//
// Ошибка только журналируется: строка уже удалена из базы, и отказ диска
// не должен превращать выполненное удаление в ошибку ответа.
func deleteSampleFiles(ctx context.Context, st referenceStorage, samples []domain.FaceSample) {
	if st == nil {
		return
	}
	for _, s := range samples {
		for _, path := range []string{s.PhotoPath, s.ThumbPath} {
			if path == "" {
				continue
			}
			if err := st.DeleteStoredFile(ctx, path); err != nil {
				log.Warn().Err(err).Str("path", path).Msg("интеграция лиц: не удалось удалить файл сэмпла")
			}
		}
	}
}

// cropJPEG вырезает лицо для миниатюры: в карточке должен быть человек,
// а не весь коридор с маленькой фигурой в углу.
func cropJPEG(data []byte, bbox [4]int) []byte {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	x1, y1, x2, y2 := bbox[0], bbox[1], bbox[2], bbox[3]
	if x2 <= x1 || y2 <= y1 {
		return nil
	}
	padX, padY := (x2-x1)/5, (y2-y1)/5
	x1, y1 = maxInt(0, x1-padX), maxInt(0, y1-padY)
	if x2+padX > img.Bounds().Dx() {
		x2 = img.Bounds().Dx()
	} else {
		x2 += padX
	}
	if y2+padY > img.Bounds().Dy() {
		y2 = img.Bounds().Dy()
	} else {
		y2 += padY
	}
	if x2 <= x1 || y2 <= y1 {
		return nil
	}
	crop := img.(interface {
		SubImage(r image.Rectangle) image.Image
	}).SubImage(
		image.Rect(x1, y1, x2, y2))
	out := new(bytes.Buffer)
	if err := jpeg.Encode(out, crop, &jpeg.Options{Quality: 85}); err != nil {
		return nil
	}
	return out.Bytes()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func dotProduct(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

func vectorNormLocal(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func cosineSim(a, b []float32) float64 {
	na, nb := vectorNormLocal(a), vectorNormLocal(b)
	if na == 0 || nb == 0 {
		return 0
	}
	return dotProduct(a, b) / (na * nb)
}
