package handlers

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
)

// voiceSampleRepo -- методы картотеки, которые нужны голосовой интеграции.
//
// Узкий интерфейс, а не конкретный репозиторий: приёмку голоса можно
// проверить на заглушке, не поднимая PostgreSQL.
type voiceSampleRepo interface {
	GetFace(ctx context.Context, id uuid.UUID) (*domain.KnownFace, error)
	GetFaceByName(ctx context.Context, name string) (*domain.KnownFace, error)
	CreateFace(ctx context.Context, f *domain.KnownFace, embedding []float32) error
	UpdateFace(ctx context.Context, id uuid.UUID, req domain.UpdateKnownFaceRequest) error
	ListFaces(ctx context.Context, withDisabled bool) ([]domain.KnownFace, error)
	DeleteFace(ctx context.Context, id uuid.UUID) error

	AddVoiceSample(ctx context.Context, faceID uuid.UUID, s *domain.VoiceSample) error
	ListVoiceSamples(ctx context.Context, faceID uuid.UUID, withEmbedding bool) ([]domain.VoiceSample, error)
	DeleteVoiceSample(ctx context.Context, faceID, id uuid.UUID) error
	DeleteAllVoiceSamples(ctx context.Context, faceID uuid.UUID) ([]domain.VoiceSample, error)
	VoiceSampleCounts(ctx context.Context) (map[string]int, error)
}

// voiceCardEmbedder считает вектор говорящего для голосовой картотеки:
// реализуется NATS-клиентом, который спрашивает ai-detector. Имя отличено
// от апстримного handlers.VoiceEmbedder (эталон голоса из файла) — сигнатуры
// разные и в одном пакете не уживаются.
type VoiceCardEmbedder interface {
	Embed(ctx context.Context, raw []byte, pcm16 bool, sampleRate int) (domain.VoiceEmbedReply, error)
}

// voiceMatcher сравнивает вектор с голосовой галереей.
type VoiceMatcher interface {
	MatchScores(embedding []float32) map[string]float64
	Threshold() float64
	Invalidate()
}

// VoiceRegistryHandler -- голосовая половина картотеки: приём сэмплов,
// идентификация и совместимый с identity фасад профилей.
type VoiceRegistryHandler struct {
	repo     voiceSampleRepo
	embedder VoiceCardEmbedder
	voices   VoiceMatcher

	maxSamples  int
	dedupCos    float64
	crossLimit  float64
	minDuration float64
	minPeak     int
	maxClip     float64
}

func NewVoiceRegistryHandler(repo voiceSampleRepo, embedder VoiceCardEmbedder, voices VoiceMatcher) *VoiceRegistryHandler {
	return &VoiceRegistryHandler{
		repo:        repo,
		embedder:    embedder,
		voices:      voices,
		maxSamples:  integrationEnvInt("VOICE_MAX_SAMPLES", 24),
		dedupCos:    integrationEnvFloat("VOICE_DEDUP_COSINE", 0.95),
		crossLimit:  integrationEnvFloat("VOICE_CROSS_MATCH_LIMIT", 0.6),
		minDuration: integrationEnvFloat("VOICE_MIN_DURATION", 1.0),
		minPeak:     integrationEnvInt("VOICE_MIN_PEAK", 300),
		maxClip:     integrationEnvFloat("VOICE_MAX_CLIP", 0.01),
	}
}

// voiceIdentifyResult -- ответ идентификации: и ключ профиля, и исходное имя.
//
// person намеренно в нижнем регистре: identity адресовала людей ключом
// profiles.json, и голосовой шлюз ищет honorific именно по нему. name --
// как человека зовут в картотеке, для карточки и логов.
type voiceIdentifyResult struct {
	Person      string  `json:"person"`
	Name        string  `json:"name,omitempty"`
	DisplayName string  `json:"display_name,omitempty"`
	Honorific   string  `json:"honorific"`
	Confidence  float64 `json:"confidence"`
	Threshold   float64 `json:"threshold"`
}

// Identify распознаёт говорящего по присланному аудио.
// POST /api/v1/integration/voice/identify
func (h *VoiceRegistryHandler) Identify(w http.ResponseWriter, r *http.Request) {
	if h.embedder == nil || h.voices == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice recognition is not ready"})
		return
	}
	raw, ok := readAudioUpload(w, r, "file")
	if !ok {
		return
	}
	reply, err := h.embedder.Embed(r.Context(), raw, false, 0)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice recognition is not ready"})
		return
	}
	writeJSON(w, http.StatusOK, h.identifyVector(r.Context(), reply.Vector))
}

// identifyVector сопоставляет вектор с профилями и достаёт honorific.
func (h *VoiceRegistryHandler) identifyVector(ctx context.Context, vector []float32) voiceIdentifyResult {
	out := voiceIdentifyResult{
		Person: "unknown", Honorific: "", Threshold: h.voices.Threshold(),
	}
	scores := h.voices.MatchScores(vector)
	best, bestScore := "", 0.0
	for name, score := range scores {
		if score > bestScore {
			best, bestScore = name, score
		}
	}
	out.Confidence = bestScore
	if best == "" || bestScore < h.voices.Threshold() {
		return out
	}
	out.Name = best
	out.Person = strings.ToLower(best)
	out.DisplayName = best
	if face, err := h.repo.GetFaceByName(ctx, best); err == nil {
		out.Honorific = face.Honorific
		out.DisplayName = face.Name
	}
	return out
}

// Enroll принимает голосовые сэмплы человека по имени.
// POST /api/v1/integration/voice/enroll
func (h *VoiceRegistryHandler) Enroll(w http.ResponseWriter, r *http.Request) {
	if h.embedder == nil || h.voices == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice recognition is not ready"})
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	replace := strings.EqualFold(r.FormValue("replace"), "true") || r.FormValue("replace") == "1"
	source := r.FormValue("source")
	if source == "" {
		source = "enrollment"
	}

	face, err := h.repo.GetFaceByName(r.Context(), name)
	if err != nil {
		face = &domain.KnownFace{Name: name, Enabled: true}
		if err := h.repo.CreateFace(r.Context(), face, nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	files := formFiles(r)
	if len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "files are required"})
		return
	}
	h.ingestVoiceSamples(w, r, face, files, source, replace)
}

// EnrollByFaceID принимает голосовые сэмплы по идентификатору человека.
// POST /api/v1/faces/{id}/voice/samples
//
// Отдельный путь от интеграционного: интерфейсу известен id карточки,
// а не имя, и переименование человека не должно ломать загрузку.
func (h *VoiceRegistryHandler) EnrollByFaceID(w http.ResponseWriter, r *http.Request) {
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
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
		return
	}
	files := formFiles(r)
	if len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "files are required"})
		return
	}
	replace := strings.EqualFold(r.FormValue("replace"), "true") || r.FormValue("replace") == "1"
	source := r.FormValue("source")
	if source == "" {
		source = "people-ui"
	}
	h.ingestVoiceSamples(w, r, face, files, source, replace)
}

// ingestVoiceSamples -- общий приём голосов: ворота качества, дедуп, лимит
// и запись. Один код для интеграционного API и для интерфейса людей.
func (h *VoiceRegistryHandler) ingestVoiceSamples(w http.ResponseWriter, r *http.Request,
	face *domain.KnownFace, files []*multipart.FileHeader, source string, replace bool) {

	existing, err := h.repo.ListVoiceSamples(r.Context(), face.ID, true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	used := len(existing)
	// replace освобождает лимит: иначе полную галерею нельзя было бы
	// пересобрать, и она навсегда отказывала бы новым сэмплам.
	if replace {
		used = 0
	}

	accepted := make([]domain.VoiceSample, 0)
	rejected := make([]map[string]string, 0)
	staged := make([][]float32, 0)

	for _, fh := range files {
		raw, err := readUploadedFile(fh)
		if err != nil {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": "cannot read file"})
			continue
		}
		reply, err := h.embedder.Embed(r.Context(), raw, false, 0)
		if err != nil {
			// Отказ модели -- не вина файла: возвращаем ошибку сервиса,
			// иначе оператор увидит «все файлы плохие» при мёртвом детекторе.
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "voice recognition is not ready"})
			return
		}
		if reason := h.qualityReason(reply); reason != "" {
			rejected = append(rejected, map[string]string{"name": fh.Filename, "reason": reason})
			continue
		}

		scores := h.voices.MatchScores(reply.Vector)
		// Сравнение с уже принятыми в этом запросе: кэш сервиса их ещё не
		// видит, и два одинаковых файла оба прошли бы дедуп.
		for _, vec := range staged {
			sim := cosineForHandler(reply.Vector, vec)
			for other, cur := range scores {
				if sim > cur {
					scores[other] = sim
				}
			}
			if sim > scores[face.Name] {
				scores[face.Name] = sim
			}
		}

		bad := ""
		for other, score := range scores {
			if !strings.EqualFold(other, face.Name) && score >= h.crossLimit {
				bad = "voice is closer to another person: " + other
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

		accepted = append(accepted, domain.VoiceSample{
			Embedding:   reply.Vector,
			DurationSec: reply.DurationSec,
			Peak:        reply.Peak,
			RMS:         reply.RMS,
			Score:       scores[face.Name],
			Source:      source,
		})
		staged = append(staged, reply.Vector)
	}

	if len(accepted) > 0 {
		if replace {
			if _, err := h.repo.DeleteAllVoiceSamples(r.Context(), face.ID); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}
		for i := range accepted {
			if err := h.repo.AddVoiceSample(r.Context(), face.ID, &accepted[i]); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error": "save sample failed: " + err.Error()})
				return
			}
		}
		h.voices.Invalidate()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"name": face.Name, "face_id": face.ID, "action": actionOf(accepted, replace),
		"accepted": voiceAcceptedView(accepted), "samples": used + len(accepted),
		"rejected": rejected, "max_samples_per_person": h.maxSamples,
	})
}

// qualityReason проверяет запись до сравнения с галереей.
//
// Те же ворота, что у лиц: короткий, тихий или клипованный фрагмент портит
// картотеку хуже, чем его отсутствие -- по нему человек начнёт путаться.
func (h *VoiceRegistryHandler) qualityReason(reply domain.VoiceEmbedReply) string {
	if reply.DurationSec < h.minDuration {
		return "too short: " + strconv.FormatFloat(reply.DurationSec, 'f', 2, 64) +
			"s < " + strconv.FormatFloat(h.minDuration, 'f', 1, 64) + "s"
	}
	if reply.Peak < h.minPeak {
		return "too quiet: peak " + strconv.Itoa(reply.Peak) + " < " + strconv.Itoa(h.minPeak)
	}
	if reply.ClipFrac > h.maxClip {
		return "clipping: " + strconv.FormatFloat(reply.ClipFrac*100, 'f', 1, 64) + "% samples clipped"
	}
	return ""
}

// ListSamples отдаёт датасет человека.
// GET /api/v1/integration/voice/{id}/samples
func (h *VoiceRegistryHandler) ListSamples(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	samples, err := h.repo.ListVoiceSamples(r.Context(), id, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples, "total": len(samples)})
}

// DeleteSample убирает голосовой сэмпл и сбрасывает кэш распознавания.
// DELETE /api/v1/integration/voice/{id}/samples/{sampleID}
func (h *VoiceRegistryHandler) DeleteSample(w http.ResponseWriter, r *http.Request) {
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
	if err := h.repo.DeleteVoiceSample(r.Context(), faceID, sampleID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sample not found"})
		return
	}
	h.voices.Invalidate()
	writeJSON(w, http.StatusOK, map[string]any{"deleted": sampleID.String()})
}

// --- Совместимый фасад identity ---
//
// Голосовой шлюз и панель людей ходят в identity по путям /api/profiles и
// /api/identify. Держим тот же контракт на NVR: смена одного адреса вместо
// правки всех клиентов разом.

type identityProfileView struct {
	Key             string   `json:"key"`
	DisplayName     string   `json:"display_name"`
	Honorific       string   `json:"honorific"`
	TelegramChatIDs []string `json:"telegram_chat_ids"`
	TTSVoice        string   `json:"tts_voice"`
	Notes           string   `json:"notes"`
	Updated         string   `json:"updated"`
	VoiceEnrolled   bool     `json:"voice_enrolled"`
	FaceEnrolled    bool     `json:"face_enrolled"`
	Photos          []string `json:"photos"`
}

// profileView собирает карточку в формате identity.
func profileView(f domain.KnownFace, voiceSamples int, faceEnrolled bool) identityProfileView {
	return identityProfileView{
		Key:             strings.ToLower(f.Name),
		DisplayName:     f.Name,
		Honorific:       f.Honorific,
		TelegramChatIDs: splitChatIDs(f.TelegramChatIDs),
		TTSVoice:        f.TTSVoice,
		Notes:           f.Note,
		Updated:         f.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		VoiceEnrolled:   voiceSamples > 0,
		FaceEnrolled:    faceEnrolled,
		Photos:          []string{},
	}
}

// splitChatIDs разбирает TEXT-колонку в список: identity отдаёт массив.
func splitChatIDs(raw string) []string {
	out := []string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	}) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Profiles отдаёт людей в формате identity.
// GET /api/profiles
func (h *VoiceRegistryHandler) Profiles(w http.ResponseWriter, r *http.Request) {
	faces, err := h.repo.ListFaces(r.Context(), true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	counts, err := h.repo.VoiceSampleCounts(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]identityProfileView, 0, len(faces))
	for _, f := range faces {
		out = append(out, profileView(f, counts[f.ID.String()], f.HasEmbedding))
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

type profileRequest struct {
	DisplayName     *string   `json:"display_name"`
	Honorific       *string   `json:"honorific"`
	TelegramChatIDs *[]string `json:"telegram_chat_ids"`
	TTSVoice        *string   `json:"tts_voice"`
	Notes           *string   `json:"notes"`
}

// UpsertProfile создаёт или обновляет карточку человека по ключу.
// POST /api/profiles/{key}
func (h *VoiceRegistryHandler) UpsertProfile(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(chi.URLParam(r, "key"))
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "key is required"})
		return
	}
	var req profileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}

	face, err := h.repo.GetFaceByName(r.Context(), key)
	if err != nil {
		name := key
		if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
			name = strings.TrimSpace(*req.DisplayName)
		}
		face = &domain.KnownFace{Name: name, Enabled: true}
		if err := h.repo.CreateFace(r.Context(), face, nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	upd := domain.UpdateKnownFaceRequest{
		Honorific: req.Honorific,
		TTSVoice:  req.TTSVoice,
		Note:      req.Notes,
	}
	if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
		upd.Name = req.DisplayName
	}
	if req.TelegramChatIDs != nil {
		joined := strings.Join(*req.TelegramChatIDs, ",")
		upd.TelegramChatIDs = &joined
	}
	if upd.Honorific != nil || upd.TTSVoice != nil || upd.Note != nil ||
		upd.Name != nil || upd.TelegramChatIDs != nil {
		if err := h.repo.UpdateFace(r.Context(), face.ID, upd); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	// Перечитываем: ответ должен отражать сохранённое, а не присланное.
	if updated, err := h.repo.GetFace(r.Context(), face.ID); err == nil {
		counts, _ := h.repo.VoiceSampleCounts(r.Context())
		writeJSON(w, http.StatusOK, profileView(*updated, counts[updated.ID.String()], updated.HasEmbedding))
		return
	}
	counts, _ := h.repo.VoiceSampleCounts(r.Context())
	writeJSON(w, http.StatusOK, profileView(*face, counts[face.ID.String()], face.HasEmbedding))
}

// DeleteProfile удаляет человека из картотеки вместе с биометрией.
// DELETE /api/profiles/{key}
//
// В отличие от identity, где удалялась только запись profiles.json, здесь
// карточка и галереи живут в одном месте -- и удаляются вместе, каскадом.
func (h *VoiceRegistryHandler) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(chi.URLParam(r, "key"))
	face, err := h.repo.GetFaceByName(r.Context(), key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile: " + key})
		return
	}
	if err := h.repo.DeleteFace(r.Context(), face.ID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.voices.Invalidate()
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": strings.ToLower(face.Name),
		"detail":  "profile and biometric samples removed",
	})
}

// IdentityIdentify -- /api/identify в формате identity.
// POST /api/identify
func (h *VoiceRegistryHandler) IdentityIdentify(w http.ResponseWriter, r *http.Request) {
	if h.embedder == nil || h.voices == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice recognition is not ready"})
		return
	}
	raw, ok := readAudioUpload(w, r, "file")
	if !ok {
		return
	}
	reply, err := h.embedder.Embed(r.Context(), raw, false, 0)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice recognition is not ready"})
		return
	}
	res := h.identifyVector(r.Context(), reply.Vector)
	writeJSON(w, http.StatusOK, map[string]any{
		"person":       res.Person,
		"display_name": res.DisplayName,
		"honorific":    res.Honorific,
		"confidence":   res.Confidence,
	})
}

// VoiceEnrollForProfile -- /api/profiles/{key}/voice/enroll в формате identity.
// POST /api/profiles/{key}/voice/enroll
func (h *VoiceRegistryHandler) VoiceEnrollForProfile(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if _, err := h.repo.GetFaceByName(r.Context(), key); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile: " + key})
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
		return
	}
	// Основной приём ищет человека по полю name -- подставляем ключ профиля
	// и переиспользуем его, чтобы ворота качества жили в одном месте.
	r.MultipartForm.Value["name"] = []string{key}
	h.Enroll(w, r)
}

// --- Вспомогательные ---

// readAudioUpload читает единственный аудиофайл из multipart.
func readAudioUpload(w http.ResponseWriter, r *http.Request, field string) ([]byte, bool) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart: " + err.Error()})
		return nil, false
	}
	file, _, err := r.FormFile(field)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": field + " is required"})
		return nil, false
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil || len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty audio"})
		return nil, false
	}
	return raw, true
}

// readUploadedFile читает один присланный файл.
func readUploadedFile(fh *multipart.FileHeader) ([]byte, error) {
	file, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// cosineForHandler -- косинус двух векторов для дедупа внутри запроса.
func cosineForHandler(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// actionOf подписывает итог приёма для UI.
func actionOf(accepted []domain.VoiceSample, replace bool) string {
	switch {
	case replace:
		return "replaced"
	case len(accepted) == 0:
		return "duplicate"
	default:
		return "appended"
	}
}

// voiceAcceptedView отдаёт принятые сэмплы без вектора -- биометрия
// не возвращается по сети.
func voiceAcceptedView(samples []domain.VoiceSample) []map[string]any {
	out := make([]map[string]any, 0, len(samples))
	for _, s := range samples {
		out = append(out, map[string]any{
			"sample_id": s.ID.String(), "duration_sec": s.DurationSec,
			"peak": s.Peak, "rms": s.RMS, "score": s.Score,
		})
	}
	return out
}

// VoiceRegistryRouter собирает голосовые маршруты интеграции.
func VoiceRegistryRouter(token string, h *VoiceRegistryHandler) func(chi.Router) {
	return func(r chi.Router) {
		r.Use(IntegrationAuth(token))
		r.Post("/identify", h.Identify)
		r.Post("/enroll", h.Enroll)
		r.Get("/{id}/samples", h.ListSamples)
		r.Delete("/{id}/samples/{sampleID}", h.DeleteSample)
	}
}

// IdentityCompatRouter повторяет пути identity для его клиентов.
//
// Пути абсолютные (/api/...): группа регистрируется на корневом роутере,
// рядом с /api/v1, а не внутри неё.
func IdentityCompatRouter(token string, h *VoiceRegistryHandler) func(chi.Router) {
	return func(r chi.Router) {
		r.Use(IdentityCompatAuth(token))
		r.Get("/api/profiles", h.Profiles)
		r.Post("/api/profiles/{key}", h.UpsertProfile)
		r.Delete("/api/profiles/{key}", h.DeleteProfile)
		r.Post("/api/profiles/{key}/voice/enroll", h.VoiceEnrollForProfile)
		r.Post("/api/identify", h.IdentityIdentify)
	}
}
