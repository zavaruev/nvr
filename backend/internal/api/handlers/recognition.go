package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/service"
)

// RecognitionHandler — справочники известных лиц и автомобильных номеров,
// а также настройки распознавания.
//
// Списки нужны, чтобы отличать «своих» от посторонних: обнаруженное лицо или
// номер сопоставляется со справочником, и результат сохраняется в событии.
type RecognitionHandler struct {
	repo    *postgres.RecognitionRepo
	storage *service.StorageService
	// faceEmbedder считает вектор лица по снимку — нужен, когда оператор
	// называет лицо, а вектора у события ещё нет (см. recognition_unknown.go).
	faceEmbedder FaceEmbedder
	// speaker считает вектор говорящего по звуку — чтобы записать эталон
	// голоса из загруженного файла (см. voices.go).
	speaker VoiceEmbedder
}

func NewRecognitionHandler(repo *postgres.RecognitionRepo) *RecognitionHandler {
	return &RecognitionHandler{repo: repo}
}

// WithStorage подключает хранилище для эталонных снимков.
func (h *RecognitionHandler) WithStorage(s *service.StorageService) *RecognitionHandler {
	h.storage = s
	return h
}

// --- Лица ---

// ListFaces возвращает справочник известных лиц.
// GET /api/v1/faces?all=true
func (h *RecognitionHandler) ListFaces(w http.ResponseWriter, r *http.Request) {
	withDisabled := r.URL.Query().Get("all") == "true"

	faces, err := h.repo.ListFaces(r.Context(), withDisabled)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Число голосовых сэмплов считается по галерее, а не хранится флагом:
	// иначе карточка однажды показала бы «голос есть» после его удаления.
	if counts, err := h.repo.VoiceSampleCounts(r.Context()); err == nil {
		for i := range faces {
			faces[i].VoiceSamples = counts[faces[i].ID.String()]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"faces": faces, "total": len(faces)})
}

// CreateFace регистрирует новое лицо в справочнике.
// POST /api/v1/faces
func (h *RecognitionHandler) CreateFace(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateKnownFaceRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя обязательно"})
		return
	}

	// Поля карточки сохраняются при создании: иначе они молча теряются, и карточка
	// остаётся неполной до первого PATCH, который может никогда не прийти.
	face := &domain.KnownFace{
		Name:            req.Name,
		Note:            req.Note,
		IsBlocked:       req.IsBlocked,
		Enabled:         true,
		Honorific:       req.Honorific,
		TelegramChatIDs: req.TelegramChatIDs,
		TTSVoice:        req.TTSVoice,
	}
	// Привязка к пользователю необязательна: лицо может быть в справочнике
	// без учётной записи. Неизвестный идентификатор отсеиваем до записи,
	// чтобы оператор увидел «пользователь не найден», а не ошибку внешнего
	// ключа PostgreSQL.
	if userID, ok := h.bindUserID(w, r, req.UserID); !ok {
		return
	} else if userID != nil {
		face.UserID = userID
	}

	// Вектор считаем по загруженному снимку: без него лицо попадает
	// в справочник, но в распознавании не участвует — оператор видит
	// «без биометрии» и не понимает, почему. Заодно берём вырезанное
	// лицо — его и сохраняем эталоном вместо присланного кадра.
	embedding := req.Embedding
	var faceCrop []byte
	if len(embedding) == 0 {
		embedding, faceCrop = h.embedPhotoBase64(r.Context(), req.PhotoBase64)
	}

	if err := h.repo.CreateFace(r.Context(), face, embedding); err != nil {
		// Нарушение уникальности или иная ошибка БД — отдаём понятный текст.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Снимок сохраняем после создания записи: его путь привязан к ID лица.
	// Если детектор вернул вырезанное лицо — эталоном станет оно, а не
	// кадр целиком: на общем плане лица бывает 20–100 пикселей.
	if err := h.saveReferencePhotoData(r, "faces", face.ID, req.PhotoBase64, faceCrop); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Перечитываем запись: в ответе должно быть имя привязанного
	// пользователя, а оно берётся JOIN-ом при чтении.
	if saved, err := h.repo.GetFace(r.Context(), face.ID); err == nil {
		writeJSON(w, http.StatusCreated, saved)
		return
	}
	writeJSON(w, http.StatusCreated, face)
}

// UpdateFace изменяет запись справочника лиц.
// PATCH /api/v1/faces/{id}
func (h *RecognitionHandler) UpdateFace(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req domain.UpdateKnownFaceRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "имя не может быть пустым"})
		return
	}
	// Пустая строка в user_id — «отвязать лицо от пользователя»: в запросе
	// это отличается от отсутствия поля, поэтому проверяем только непустое
	// значение.
	if req.UserID != nil {
		if _, ok := h.bindUserID(w, r, *req.UserID); !ok {
			return
		}
	}

	// Новый снимок — новая биометрия: старый вектор описывает другое фото,
	// и узнавать по нему человека нельзя. Считаем заранее, чтобы запись и
	// вектор обновлялись одним запросом. Заодно берём вырезанное лицо —
	// им и заменяем эталонный снимок.
	var faceCrop []byte
	if req.PhotoBase64 != nil && len(req.Embedding) == 0 {
		if embedding, crop := h.embedPhotoBase64(r.Context(), *req.PhotoBase64); len(embedding) > 0 {
			req.Embedding = embedding
			faceCrop = crop
		}
	}
	// Сопоставление берёт максимум по сэмплам, поэтому старые кадры победили
	// бы новый вектор, если их оставить. Очищаем их вместе с заменой снимка:
	// карточку исправляют именно тогда, когда узнавали по ней не того.
	if len(req.Embedding) > 0 {
		if _, err := h.repo.DeleteAllFaceSamples(r.Context(), id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	if err := h.repo.UpdateFace(r.Context(), id, req); err != nil {
		writeRecognitionError(w, err)
		return
	}

	if req.PhotoBase64 != nil {
		if err := h.saveReferencePhotoData(r, "faces", id, *req.PhotoBase64, faceCrop); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	face, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, face)
}

// MergeFaces объединяет записи справочника лиц.
//
// POST /api/v1/faces/{id}/merge {ids: [...]}
//
// Оператор называет одного и того же человека несколько раз (или заводит
// его руками и потом ещё раз через «Неопознанные») — получаются дубли с
// одинаковым именем. Объединение переносит события дублей на основную
// запись и удаляет лишние строки.
func (h *RecognitionHandler) MergeFaces(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sources := make([]uuid.UUID, 0, len(req.IDs))
	for _, raw := range req.IDs {
		src, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || src == id {
			// Свой же id в списке и мусор — не повод отказывать: просто
			// пропускаем, объединять запись саму с собой нечего.
			continue
		}
		sources = append(sources, src)
	}
	if len(sources) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужно выбрать хотя бы одно лицо для объединения"})
		return
	}

	face, err := h.repo.GetFace(r.Context(), id)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}

	matched, err := h.repo.MergeFaces(r.Context(), id, face.Name, sources)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"face":    face,
		"merged":  len(sources),
		"matched": matched,
	})
}

// DeleteFace удаляет лицо из справочника.
// DELETE /api/v1/faces/{id}
func (h *RecognitionHandler) DeleteFace(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.repo.DeleteFace(r.Context(), id); err != nil {
		writeRecognitionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// FacePhoto отдаёт эталонный снимок лица.
// GET /api/v1/faces/{id}/photo
//
// Вне JWT-группы: картинку запрашивает тег <img>, который не передаёт заголовок.
func (h *RecognitionHandler) FacePhoto(w http.ResponseWriter, r *http.Request) {
	h.servePhoto(w, r, "faces")
}

// --- Номера ---

// ListPlates возвращает справочник известных номеров.
// GET /api/v1/plates?all=true
func (h *RecognitionHandler) ListPlates(w http.ResponseWriter, r *http.Request) {
	withDisabled := r.URL.Query().Get("all") == "true"

	plates, err := h.repo.ListPlates(r.Context(), withDisabled)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plates": plates, "total": len(plates)})
}

// CreatePlate добавляет номер в справочник.
// POST /api/v1/plates
func (h *RecognitionHandler) CreatePlate(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateKnownPlateRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	req.Plate = strings.TrimSpace(req.Plate)
	if req.Plate == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "номер обязателен"})
		return
	}
	// Нормализуем и проверяем, что после очистки остались символы.
	if postgres.NormalizePlate(req.Plate) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "номер не содержит букв или цифр"})
		return
	}

	plate := &domain.KnownPlate{
		Plate:     req.Plate,
		Owner:     req.Owner,
		Note:      req.Note,
		IsBlocked: req.IsBlocked,
		Enabled:   true,
	}
	// Привязка к пользователю необязательна: номер может быть в справочнике
	// без учётной записи. Неизвестный идентификатор отсеиваем до записи,
	// чтобы оператор увидел «пользователь не найден», а не ошибку внешнего
	// ключа PostgreSQL.
	if userID, ok := h.bindUserID(w, r, req.UserID); !ok {
		return
	} else if userID != nil {
		plate.UserID = userID
	}

	if err := h.repo.CreatePlate(r.Context(), plate); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if err := h.saveReferencePhoto(r, "plates", plate.ID, req.PhotoBase64); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Перечитываем запись: в ответе должно быть имя привязанного
	// пользователя, а оно берётся JOIN-ом при чтении.
	saved, err := h.repo.GetPlate(r.Context(), plate.ID)
	if err != nil {
		writeJSON(w, http.StatusCreated, plate)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

// bindUserID проверяет пользователя для привязки номера или лица.
//
// Возвращает nil для пустой строки («не привязан») и false, если ответ уже
// записан в ResponseWriter — тогда вызывающему остаётся только выйти.
func (h *RecognitionHandler) bindUserID(w http.ResponseWriter, r *http.Request,
	raw string) (*uuid.UUID, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, true
	}
	id, err := uuid.Parse(value)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор пользователя"})
		return nil, false
	}
	exists, err := h.repo.UserExists(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return nil, false
	}
	if !exists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "пользователь не найден"})
		return nil, false
	}
	return &id, true
}

// UpdatePlate изменяет запись справочника номеров.
// PATCH /api/v1/plates/{id}
func (h *RecognitionHandler) UpdatePlate(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req domain.UpdateKnownPlateRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Plate != nil && postgres.NormalizePlate(*req.Plate) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "номер не содержит букв или цифр"})
		return
	}
	// Пустая строка в user_id — «отвязать номер от пользователя»: в запросе
	// это отличается от отсутствия поля, и проверять нужно только непустое
	// значение.
	if req.UserID != nil {
		if _, ok := h.bindUserID(w, r, *req.UserID); !ok {
			return
		}
	}

	if err := h.repo.UpdatePlate(r.Context(), id, req); err != nil {
		writeRecognitionError(w, err)
		return
	}

	plate, err := h.repo.GetPlate(r.Context(), id)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plate)
}

// MergePlates объединяет записи справочника номеров.
//
// POST /api/v1/plates/{id}/merge {ids: [...]}
//
// Один автомобиль заводят дважды (с другим написанием, с пробелом, латиницей
// вместо кириллицы), и в справочнике появляются две строки. У лиц такое
// объединение было, у номеров — нет: дубли приходилось удалять вручную, теряя
// связь с уже случившимися событиями. Здесь события дублей переезжают на
// основную запись, а лишние строки удаляются.
func (h *RecognitionHandler) MergePlates(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sources := make([]uuid.UUID, 0, len(req.IDs))
	for _, raw := range req.IDs {
		src, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || src == id {
			// Свой же id и мусор пропускаем: объединять запись саму с собой
			// нечего, а отказывать из-за этого — только злить оператора.
			continue
		}
		sources = append(sources, src)
	}
	if len(sources) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "нужно выбрать хотя бы один номер для объединения"})
		return
	}

	target, err := h.repo.GetPlate(r.Context(), id)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}

	// Подпись события — то же, что и при распознавании: владелец, если он
	// есть, иначе сам номер. Иначе после объединения в архиве появилось бы
	// имя, которого оператор не видит в справочнике.
	name := target.Plate
	if strings.TrimSpace(target.Owner) != "" {
		name = target.Owner
	}

	matched, err := h.repo.MergePlates(r.Context(), id, name, sources)
	if err != nil {
		writeRecognitionError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"plate":   target,
		"merged":  len(sources),
		"matched": matched,
	})
}

// DeletePlate удаляет номер из справочника.
// DELETE /api/v1/plates/{id}
func (h *RecognitionHandler) DeletePlate(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.repo.DeletePlate(r.Context(), id); err != nil {
		writeRecognitionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PlatePhoto отдаёт снимок автомобиля из справочника.
// GET /api/v1/plates/{id}/photo
func (h *RecognitionHandler) PlatePhoto(w http.ResponseWriter, r *http.Request) {
	h.servePhoto(w, r, "plates")
}

// --- Пороги на камеру ---

// CameraThresholds отдаёт пороги, заданные на камеру.
//
// GET /api/v1/recognition/camera-thresholds
//
// Отдаются только камеры с переопределением: остальные работают по общим
// настройкам, и присылать их сюда значило бы заставлять интерфейс
// догадываться, где настройка есть, а где нет.
func (h *RecognitionHandler) CameraThresholds(w http.ResponseWriter, r *http.Request) {
	overrides, err := h.repo.CameraThresholds(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	items := make([]map[string]any, 0, len(overrides))
	for id, over := range overrides {
		items = append(items, map[string]any{
			"camera_id":    id.String(),
			"face_cluster": over.FaceCluster,
			"search":       over.Search,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"thresholds": items, "total": len(items)})
}

// SetCameraThresholds сохраняет пороги одной камеры.
//
// PUT /api/v1/recognition/camera-thresholds/{id}
// {"face_cluster": 0.52, "search": null}
//
// Запрос заменяет оба порога целиком, а не дополняет: null означает
// «как в общих настройках». Так у интерфейса нет способа оставить
// настройку в неопределённом состоянии («поле не прислали — не трогаем»),
// из-за которого ползунок и база расходятся.
func (h *RecognitionHandler) SetCameraThresholds(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req struct {
		FaceCluster *float64 `json:"face_cluster"`
		Search      *float64 `json:"search"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	for name, value := range map[string]*float64{"face_cluster": req.FaceCluster, "search": req.Search} {
		if value != nil && (*value < 0 || *value > 1) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "порог " + name + " должен быть в диапазоне 0..1"})
			return
		}
	}

	if err := h.repo.SetCameraThresholds(r.Context(), id, req.FaceCluster, req.Search); err != nil {
		writeRecognitionError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"camera_id":    id.String(),
		"face_cluster": req.FaceCluster,
		"search":       req.Search,
	})
}

// --- Настройки распознавания ---

// GetSettings возвращает настройки распознавания лиц и номеров.
// GET /api/v1/settings/recognition
func (h *RecognitionHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	s, err := h.repo.GetRecognitionSettings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// UpdateSettings изменяет настройки распознавания.
// PATCH /api/v1/settings/recognition
func (h *RecognitionHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req domain.UpdateRecognitionSettingsRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if req.Faces != nil {
		if req.Faces.Threshold < 0 || req.Faces.Threshold > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "порог лиц должен быть в диапазоне 0..1"})
			return
		}
	}
	if req.Plates != nil {
		if req.Plates.Threshold < 0 || req.Plates.Threshold > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "порог номеров должен быть в диапазоне 0..1"})
			return
		}
		// Порог атрибутов машины — доля уверенности, как и остальные:
		// значение вне 0..1 либо отбросило бы всё, либо не отсекало ничего,
		// и в обоих случаях это не то, что хотел оператор.
		if req.Plates.VehicleMinConfidence < 0 || req.Plates.VehicleMinConfidence > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "порог атрибутов машины должен быть в диапазоне 0..1"})
			return
		}
	}

	s, err := h.repo.UpdateRecognitionSettings(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// Stats возвращает размеры справочников.
// GET /api/v1/recognition/stats
func (h *RecognitionHandler) Stats(w http.ResponseWriter, r *http.Request) {
	faces, plates, err := h.repo.Counts(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"faces": faces, "plates": plates})
}

// --- Вспомогательные ---

// embedPhotoBase64 считает вектор лица по снимку в base64.
//
// Пустой результат — не ошибка: снимок сохраняется в любом случае, а
// биометрию оператор досчитает кнопкой («без биометрии» в карточке).
// Второй результат — вырезанное лицо (эталон), nil, если детектор его не дал.
func (h *RecognitionHandler) embedPhotoBase64(ctx context.Context, photoBase64 string) ([]float32, []byte) {
	if h.faceEmbedder == nil || photoBase64 == "" {
		return nil, nil
	}
	// Клиент может прислать data-URL — отделяем префикс.
	if idx := strings.Index(photoBase64, ","); idx >= 0 && strings.HasPrefix(photoBase64, "data:") {
		photoBase64 = photoBase64[idx+1:]
	}
	data, err := base64.StdEncoding.DecodeString(photoBase64)
	if err != nil || len(data) == 0 {
		return nil, nil
	}
	embedding, crop, err := h.faceEmbedder.EmbedFace(ctx, data)
	if err != nil {
		log.Warn().Err(err).Msg("лицо: не удалось посчитать биометрию по снимку")
		return nil, nil
	}
	return embedding, crop
}

// saveReferencePhotoData сохраняет эталонный снимок: вырезанное лицо от
// детектора, а если его нет (старый детектор или лицо не нашлось) —
// присланный base64 целиком.
//
// Почему кроп, а не то, что прислал клиент: клиент присылает кадр — из
// карточки события это общий план камеры, где лицо занимает 20–100 пикселей.
// В справочнике же должен лежать портрет: по нему оператор видит, кого
// назвал, и по нему же можно пересчитать вектор.
func (h *RecognitionHandler) saveReferencePhotoData(r *http.Request, kind string, id uuid.UUID, photoBase64 string, crop []byte) error {
	if len(crop) > 0 {
		return h.saveReferencePhotoBytes(r.Context(), kind, id, crop)
	}
	return h.saveReferencePhoto(r, kind, id, photoBase64)
}

// saveReferencePhoto сохраняет эталонный снимок и привязывает его к записи.
func (h *RecognitionHandler) saveReferencePhoto(r *http.Request, kind string, id uuid.UUID, photoBase64 string) error {
	if photoBase64 == "" {
		return nil
	}

	// Клиент может прислать data-URL целиком — отделяем префикс.
	if idx := strings.Index(photoBase64, ","); idx >= 0 && strings.HasPrefix(photoBase64, "data:") {
		photoBase64 = photoBase64[idx+1:]
	}

	data, err := base64.StdEncoding.DecodeString(photoBase64)
	if err != nil {
		return errors.New("снимок не является корректным base64")
	}
	if len(data) > 8<<20 {
		return errors.New("снимок слишком большой (максимум 8 МБ)")
	}
	return h.saveReferencePhotoBytes(r.Context(), kind, id, data)
}

// saveReferencePhotoBytes сохраняет готовые байты эталонного снимка.
func (h *RecognitionHandler) saveReferencePhotoBytes(ctx context.Context, kind string, id uuid.UUID, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if h.storage == nil {
		return errors.New("хранилище недоступно")
	}
	path, err := h.storage.SaveReferencePhoto(ctx, kind, id, data)
	if err != nil {
		return err
	}

	switch kind {
	case "faces":
		return h.repo.UpdateFacePhoto(ctx, id, path)
	case "plates":
		return h.repo.UpdatePlatePhoto(ctx, id, path)
	}
	return nil
}

// servePhoto отдаёт эталонный снимок из хранилища.
func (h *RecognitionHandler) servePhoto(w http.ResponseWriter, r *http.Request, kind string) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var storedPath string
	switch kind {
	case "faces":
		f, err := h.repo.GetFace(r.Context(), id)
		if err != nil {
			writeRecognitionError(w, err)
			return
		}
		storedPath = f.PhotoPath
	case "plates":
		p, err := h.repo.GetPlate(r.Context(), id)
		if err != nil {
			writeRecognitionError(w, err)
			return
		}
		storedPath = p.PhotoPath
	}

	if storedPath == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "снимок не задан"})
		return
	}
	if h.storage == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "хранилище недоступно"})
		return
	}

	data, _, err := h.storage.ReadStoredFile(r.Context(), storedPath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "не удалось прочитать снимок"})
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	// Снимок справочника меняется редко, но по фиксированному URL —
	// запрещаем кеширование, иначе после замены фото виден старый кадр.
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(data)
}

// writeRecognitionError переводит ошибки репозитория в HTTP-коды.
func writeRecognitionError(w http.ResponseWriter, err error) {
	if errors.Is(err, postgres.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "запись не найдена"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}
