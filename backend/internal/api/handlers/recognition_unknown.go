package handlers

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/vector"
)

// FaceEmbedder — источник вектора лица по снимку.
//
// В бою это NATS-запрос к детектору (там модель InsightFace), в тестах —
// подмена. Интерфейс, а не конкретный клиент: обработчику важно только
// «дай вектор по картинке» — и заодно вырезанное лицо для эталона.
type FaceEmbedder interface {
	// EmbedFace возвращает вектор лица и JPEG с вырезанным лицом (эталон).
	// Кроп может быть nil: старый детектор его не присылает.
	EmbedFace(ctx context.Context, jpeg []byte) (vector []float32, crop []byte, err error)
}

// WithFaceEmbedder подключает досчёт векторов лиц.
func (h *RecognitionHandler) WithFaceEmbedder(e FaceEmbedder) *RecognitionHandler {
	h.faceEmbedder = e
	return h
}

// unknownFaceCluster — группа похожих неопознанных лиц.
type unknownFaceCluster struct {
	// EventID — представитель: самое свежее событие группы. По нему
	// показывается снимок и с него же берётся вектор при названии.
	EventID     string    `json:"event_id"`
	CameraID    string    `json:"camera_id"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
	Count       int       `json:"count"`
	SnapshotURL string    `json:"snapshot_url"`
	// EventIDs — остальные события группы (до 20), чтобы можно было
	// посмотреть, где ещё видели этого человека.
	EventIDs []string `json:"event_ids"`
}

// UnknownFaces отдаёт неопознанные лица, сгруппированные по похожести.
//
// GET /api/v1/faces/unknown?days=30&limit=50
//
// Зачем группировка: за сутки одно и то же лицо попадает в кадр десятки
// раз. Список событий оператор не разберёт, а группа «этот человек,
// 24 раза, последний раз в 18:40» — это ровно то, что нужно назвать.
func (h *RecognitionHandler) UnknownFaces(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}

	days := queryInt(r, "days", 30, 1, 365)
	limit := queryInt(r, "limit", 40, 1, 200)
	since := time.Now().AddDate(0, 0, -days)

	// Векторы для старых событий досчитываем здесь же: их нет только у
	// событий до миграции 063, и считается это один раз на событие.
	h.fillFaceEmbeddings(r.Context(), since, 150)

	threshold := 0.45
	if cfg, err := h.repo.GetRecognitionSettings(r.Context()); err == nil && cfg.Faces.Threshold > 0 {
		threshold = cfg.Faces.Threshold
	}

	faces, err := h.repo.UnmatchedFaceEvents(r.Context(), since, limit*20)
	if err != nil {
		log.Warn().Err(err).Msg("неопознанные лица: не удалось прочитать события")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось прочитать лица"})
		return
	}

	// Пороги, заданные на камеру. Ошибка чтения не повод отказывать: без
	// переопределений список строится по общему порогу, то есть работает
	// ровно так, как до появления настройки.
	perCamera, err := h.repo.CameraThresholds(r.Context())
	if err != nil {
		log.Warn().Err(err).Msg("неопознанные лица: не удалось прочитать пороги по камерам")
		perCamera = nil
	}

	clusters := clusterFaces(faces, threshold, perCamera, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"clusters":         clusters,
		"total":            len(clusters),
		"threshold":        threshold,
		"cameras_override": len(perCamera),
		"period_days":      days,
	})
}

// NameUnknownFace называет лицо и закрепляет имя за уже записанными
// событиями этого человека.
//
// POST /api/v1/faces/unknown/name {event_id, name, note, is_blocked}
func (h *RecognitionHandler) NameUnknownFace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EventID   string `json:"event_id"`
		Name      string `json:"name"`
		Note      string `json:"note"`
		IsBlocked bool   `json:"is_blocked"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя обязательно"})
		return
	}
	eventID, err := uuid.Parse(strings.TrimSpace(req.EventID))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный event_id"})
		return
	}

	face, err := h.faceForEvent(r.Context(), eventID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, postgres.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	known := &domain.KnownFace{
		Name:      name,
		Note:      strings.TrimSpace(req.Note),
		IsBlocked: req.IsBlocked,
		Enabled:   true,
	}
	if err := h.repo.CreateFace(r.Context(), known, face.Embedding); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Эталонный снимок — вырезанное лицо, а не кадр целиком: на кадре
	// человек может занимать десятки пикселей. Кроп просим у детектора,
	// а его отсутствие (старый детектор) — не повод не сохранить хоть что-то.
	if data, err := h.readSnapshot(r.Context(), face.SnapshotPath); err == nil && len(data) > 0 {
		photo := data
		if h.faceEmbedder != nil {
			if _, crop, cropErr := h.faceEmbedder.EmbedFace(r.Context(), data); cropErr == nil && len(crop) > 0 {
				photo = crop
			}
		}
		if path, err := h.storage.SaveReferencePhoto(r.Context(), "faces", known.ID, photo); err == nil {
			_ = h.repo.UpdateFacePhoto(r.Context(), known.ID, path)
			known.PhotoPath = path
		}
	}

	matched := h.backfillFaceName(r.Context(), known, face.Embedding)
	writeJSON(w, http.StatusCreated, map[string]any{
		"face":    known,
		"matched": matched,
	})
}

// SeenPlates отдаёт номера, которые встречались в кадре за период.
//
// GET /api/v1/plates/seen?days=30&limit=100
func (h *RecognitionHandler) SeenPlates(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}

	days := queryInt(r, "days", 30, 1, 365)
	limit := queryInt(r, "limit", 100, 1, 500)
	since := time.Now().AddDate(0, 0, -days)

	plates, err := h.repo.SeenPlates(r.Context(), since, limit)
	if err != nil {
		log.Warn().Err(err).Msg("номера в кадре: не удалось прочитать события")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось прочитать номера"})
		return
	}

	out := make([]map[string]any, 0, len(plates))
	for _, item := range plates {
		out = append(out, map[string]any{
			"plate":        item.Plate,
			"count":        item.Count,
			"last_seen":    item.LastSeen,
			"camera_id":    item.CameraID,
			"event_id":     item.EventID,
			"snapshot_url": "/api/v1/events/" + item.EventID.String() + "/snapshot",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"plates":      out,
		"total":       len(out),
		"period_days": days,
	})
}

// NameSeenPlate записывает номер в справочник с именем владельца и
// проставляет это имя уже записанным событиям.
//
// POST /api/v1/plates/seen/name {plate, owner, note, is_blocked}
func (h *RecognitionHandler) NameSeenPlate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Plate     string `json:"plate"`
		Owner     string `json:"owner"`
		Note      string `json:"note"`
		IsBlocked bool   `json:"is_blocked"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	plate := strings.TrimSpace(req.Plate)
	owner := strings.TrimSpace(req.Owner)
	if plate == "" || owner == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужны номер и имя владельца"})
		return
	}

	// Номер мог уже быть в справочнике — тогда дописываем владельца,
	// а не падаем на уникальности.
	existing, err := h.repo.FindPlate(r.Context(), plate)
	var known *domain.KnownPlate
	if err == nil && existing != nil {
		update := domain.UpdateKnownPlateRequest{Owner: &owner}
		if note := strings.TrimSpace(req.Note); note != "" {
			update.Note = &note
		}
		if req.IsBlocked {
			blocked := true
			update.IsBlocked = &blocked
		}
		if err := h.repo.UpdatePlate(r.Context(), existing.ID, update); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		existing.Owner = owner
		known = existing
	} else {
		known = &domain.KnownPlate{
			Plate:     plate,
			Owner:     owner,
			Note:      strings.TrimSpace(req.Note),
			IsBlocked: req.IsBlocked,
		}
		if err := h.repo.CreatePlate(r.Context(), known); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	matched, err := h.repo.BackfillPlateEvents(r.Context(), plate, known.ID, owner)
	if err != nil {
		log.Warn().Err(err).Str("plate", plate).Msg("не удалось проставить имя номеру задним числом")
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"plate":   known,
		"matched": matched,
	})
}

// faceAppearance — кадр, в котором модель узнала конкретное лицо.
type faceAppearance struct {
	EventID     string    `json:"event_id"`
	CameraID    string    `json:"camera_id"`
	CameraName  string    `json:"camera_name"`
	Timestamp   time.Time `json:"timestamp"`
	SnapshotURL string    `json:"snapshot_url"`
	// Score — косинус между эталоном из справочника и вектором кадра.
	Score float64 `json:"score"`
}

// FaceAppearances отдаёт кадры, где видели это лицо.
//
// GET /api/v1/faces/{id}/appearances?days=30&limit=60&min=0.45
//
// Оператор спрашивает «когда мы последний раз видели Катю», и отвечать
// перебором архива глазами — не ответ. Сравниваем вектор эталона с
// векторами событий за период: получается список кадров с временем и
// камерой, отсортированный от свежих к старым.
func (h *RecognitionHandler) FaceAppearances(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный id"})
		return
	}

	days := queryInt(r, "days", 30, 1, 365)
	limit := queryInt(r, "limit", 60, 1, 200)
	since := time.Now().AddDate(0, 0, -days)

	threshold := 0.45
	if cfg, err := h.repo.GetRecognitionSettings(r.Context()); err == nil && cfg.Faces.Threshold > 0 {
		threshold = cfg.Faces.Threshold
	}
	// Порог можно ослабить или ужесточить из интерфейса: на одной камере
	// модель уверена, на другой похожие лица дают косинус ниже.
	if raw := strings.TrimSpace(r.URL.Query().Get("min")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && v <= 1 {
			threshold = v
		}
	}

	face, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, postgres.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": "лицо не найдено"})
		return
	}

	embedding, err := h.repo.KnownFaceEmbedding(r.Context(), id)
	if err != nil && !errors.Is(err, postgres.ErrNotFound) {
		log.Warn().Err(err).Msg("лицо: не удалось прочитать вектор эталона")
	}
	if len(embedding) == 0 {
		// Снимок мог быть загружен без расчёта биометрии — сообщаем прямо,
		// интерфейс предложит досчитать.
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         "у лица не рассчитана биометрия — нажмите «Рассчитать биометрию»",
			"has_embedding": false,
		})
		return
	}

	// События читаем с запасом: после сравнения останется часть, а лимит
	// ответа задаёт страницу.
	events, err := h.repo.FaceEventsWithEmbedding(r.Context(), since, limit*20)
	if err != nil {
		log.Warn().Err(err).Msg("лицо: не удалось прочитать события")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось прочитать лица"})
		return
	}

	items := make([]faceAppearance, 0, limit)
	for _, item := range events {
		if len(item.Embedding) != len(embedding) {
			continue
		}
		score := float64(vector.Cosine(item.Embedding, embedding))
		if score < threshold {
			continue
		}
		items = append(items, faceAppearance{
			EventID:     item.EventID.String(),
			CameraID:    item.CameraID.String(),
			CameraName:  item.CameraName,
			Timestamp:   item.Timestamp,
			SnapshotURL: "/api/v1/events/" + item.EventID.String() + "/snapshot",
			Score:       score,
		})
		if len(items) >= limit {
			break
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"face":        face,
		"items":       items,
		"total":       len(items),
		"threshold":   threshold,
		"period_days": days,
	})
}

// RecomputeFaceEmbedding считает биометрию по эталонному снимку лица.
//
// POST /api/v1/faces/{id}/embedding
//
// Нужен для записей, добавленных до того, как бэкенд начал считать вектор
// сам: снимок есть, а в распознавании лицо не участвует.
func (h *RecognitionHandler) RecomputeFaceEmbedding(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный id"})
		return
	}

	face, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, postgres.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": "лицо не найдено"})
		return
	}
	if face.PhotoPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "у лица нет эталонного снимка — загрузите фото"})
		return
	}
	if h.faceEmbedder == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "детектор лиц недоступен"})
		return
	}

	embedding, crop, err := h.embedSnapshot(r.Context(), face.PhotoPath)
	if err != nil {
		log.Warn().Err(err).Msg("лицо: не удалось посчитать биометрию")
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "не удалось посчитать биометрию"})
		return
	}
	if len(embedding) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "на эталонном снимке не нашлось лица — загрузите фото, где лицо видно крупно и в анфас",
		})
		return
	}

	update := domain.UpdateKnownFaceRequest{Embedding: embedding}
	if err := h.repo.UpdateFace(r.Context(), id, update); err != nil {
		writeRecognitionError(w, err)
		return
	}

	// Заодно чиним эталонный снимок: если в справочнике лежал кадр целиком
	// (так его сохранял старый код), заменяем его вырезанным лицом. Иначе
	// «пересчитать» оставляло бы мелкое лицо на общем плане, и оператору
	// всё равно было бы не понять, кого узнают.
	if len(crop) > 0 {
		if saveErr := h.saveReferencePhotoBytes(r.Context(), "faces", id, crop); saveErr != nil {
			log.Warn().Err(saveErr).Msg("лицо: не удалось сохранить вырезанное лицо эталоном")
		}
	}

	updated, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// faceForEvent возвращает вектор лица события, досчитывая его при
// необходимости из снимка.
func (h *RecognitionHandler) faceForEvent(ctx context.Context, eventID uuid.UUID) (*postgres.FaceEvent, error) {
	if face, err := h.repo.FaceEventByID(ctx, eventID); err == nil && len(face.Embedding) > 0 {
		return face, nil
	}

	path, err := h.repo.SnapshotPathByEventID(ctx, eventID)
	if err != nil {
		return nil, postgres.ErrNotFound
	}
	if path == "" {
		return nil, errors.New("у события нет снимка — назвать лицо не по чему")
	}

	embedding, _, err := h.embedSnapshot(ctx, path)
	if err != nil {
		return nil, err
	}
	if len(embedding) == 0 {
		return nil, errors.New("на снимке не нашлось лица")
	}

	var cameraID uuid.UUID
	var ts time.Time
	if face, err := h.repo.FaceEventByID(ctx, eventID); err == nil {
		cameraID, ts = face.CameraID, face.Timestamp
	} else {
		ts = time.Now()
	}
	if err := h.repo.SaveFaceEmbedding(ctx, eventID, cameraID, ts, embedding); err != nil {
		log.Warn().Err(err).Msg("не удалось сохранить посчитанный вектор лица")
	}

	return &postgres.FaceEvent{
		EventID:      eventID,
		CameraID:     cameraID,
		Timestamp:    ts,
		SnapshotPath: path,
		Embedding:    embedding,
	}, nil
}

// fillFaceEmbeddings досчитывает векторы для событий, у которых их нет.
//
// Ограничение по числу и по времени: список неопознанных должен открыться
// быстро даже на архиве из тысяч лиц. Остальное досчитается в следующий раз.
func (h *RecognitionHandler) fillFaceEmbeddings(ctx context.Context, since time.Time, limit int) {
	if h.faceEmbedder == nil || h.repo == nil {
		return
	}
	missing, err := h.repo.FaceEventsMissingEmbedding(ctx, since, limit)
	if err != nil || len(missing) == 0 {
		return
	}

	deadline, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	filled := 0
	for _, item := range missing {
		if deadline.Err() != nil {
			break
		}
		embedding, _, err := h.embedSnapshot(deadline, item.SnapshotPath)
		if err != nil || len(embedding) == 0 {
			continue
		}
		if err := h.repo.SaveFaceEmbedding(deadline, item.EventID, item.CameraID,
			item.Timestamp, embedding); err != nil {
			continue
		}
		filled++
	}
	if filled > 0 {
		log.Info().Int("событий", filled).Msg("лица: досчитаны векторы для неопознанных")
	}
}

// embedSnapshot читает снимок и просит у детектора вектор лица.
//
// Второе значение — вырезанное лицо (эталон), может быть nil.
func (h *RecognitionHandler) embedSnapshot(ctx context.Context, storedPath string) ([]float32, []byte, error) {
	data, err := h.readSnapshot(ctx, storedPath)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, nil
	}
	return h.faceEmbedder.EmbedFace(ctx, data)
}

// readSnapshot читает файл снимка из хранилища.
func (h *RecognitionHandler) readSnapshot(ctx context.Context, storedPath string) ([]byte, error) {
	if h.storage == nil || storedPath == "" {
		return nil, nil
	}
	data, _, err := h.storage.ReadStoredFile(ctx, storedPath)
	return data, err
}

// backfillFaceName проставляет имя всем уже записанным событиям этого
// человека: сравнивает векторы и обновляет те, что похожи не меньше порога.
func (h *RecognitionHandler) backfillFaceName(ctx context.Context,
	known *domain.KnownFace, embedding []float32) int64 {
	threshold := 0.45
	if cfg, err := h.repo.GetRecognitionSettings(ctx); err == nil && cfg.Faces.Threshold > 0 {
		threshold = cfg.Faces.Threshold
	}

	// Год назад — практический предел: глубже события всё равно чистятся.
	since := time.Now().AddDate(-1, 0, 0)
	events, err := h.repo.UnmatchedFaceEvents(ctx, since, 5000)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось прочитать лица для простановки имени")
		return 0
	}

	ids := make([]uuid.UUID, 0, 64)
	for _, item := range events {
		if len(item.Embedding) != len(embedding) {
			continue
		}
		if float64(vector.Cosine(item.Embedding, embedding)) >= threshold {
			ids = append(ids, item.EventID)
		}
	}
	if len(ids) == 0 {
		return 0
	}

	matched, err := h.repo.SetEventsMatched(ctx, ids, known.ID, known.Name, string(domain.MatchKnown))
	if err != nil {
		log.Warn().Err(err).Msg("не удалось проставить имя лица событиям")
		return 0
	}
	return matched
}

// clusterFaces группирует лица по похожести.
//
// Жадный проход по убыванию времени: событие относится к первой группе,
// чей представитель похож на него не меньше порога, иначе становится
// представителем новой. Порог — тот же, что у распознавания: одна и та
// же мера похожести не должна давать разные ответы в разных местах.
//
// Исключение — камера со своим порогом. Ракурс и свет у камер разные, и
// один порог на всех либо склеивает разных людей на «лёгкой» камере,
// либо дробит одного человека на «трудной». Поэтому лицо сравнивается с
// соседом по своей камере её порогом, а с лицом с ДРУГОЙ камеры — общим:
// чужой ракурс местной настройкой не описывается.
func clusterFaces(faces []postgres.FaceEvent, threshold float64,
	perCamera map[uuid.UUID]postgres.CameraThresholds, limit int) []unknownFaceCluster {
	type group struct {
		rep      postgres.FaceEvent
		first    time.Time
		last     time.Time
		count    int
		eventIDs []string
	}

	groups := make([]*group, 0, len(faces))
	for _, face := range faces {
		var target *group
		for _, g := range groups {
			if len(g.rep.Embedding) != len(face.Embedding) {
				continue
			}
			limit := threshold
			if face.CameraID == g.rep.CameraID {
				if over, ok := perCamera[face.CameraID]; ok && over.FaceCluster != nil {
					limit = *over.FaceCluster
				}
			}
			if float64(vector.Cosine(face.Embedding, g.rep.Embedding)) >= limit {
				target = g
				break
			}
		}
		if target == nil {
			groups = append(groups, &group{
				rep:      face,
				first:    face.Timestamp,
				last:     face.Timestamp,
				count:    1,
				eventIDs: []string{face.EventID.String()},
			})
			continue
		}
		target.count++
		if face.Timestamp.Before(target.first) {
			target.first = face.Timestamp
		}
		if len(target.eventIDs) < 20 {
			target.eventIDs = append(target.eventIDs, face.EventID.String())
		}
	}

	out := make([]unknownFaceCluster, 0, len(groups))
	for _, g := range groups {
		out = append(out, unknownFaceCluster{
			EventID:     g.rep.EventID.String(),
			CameraID:    g.rep.CameraID.String(),
			FirstSeen:   g.first,
			LastSeen:    g.last,
			Count:       g.count,
			SnapshotURL: "/api/v1/events/" + g.rep.EventID.String() + "/snapshot",
			EventIDs:    g.eventIDs,
		})
	}

	// Крупные и свежие группы — первыми: их оператор и захочет назвать.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// queryInt читает числовой параметр запроса с проверкой границ.
func queryInt(r *http.Request, name string, def, min, max int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return def
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}
