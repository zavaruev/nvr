package handlers

import (
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

// maxReembedBatch — сколько лиц пересчитывать за один запрос.
//
// Пересчёт идёт через детектор: каждое лицо — это чтение снимка, вырезание
// лица и прогон ArcFace. Сотни лиц в одном HTTP-запросе означали бы минуты
// ожидания и оборванное соединение; поэтому порция ограничена, а интерфейс
// повторяет вызов, пока остаток не станет нулём.
const maxReembedBatch = 100

// reembedResponse — итог одной порции пересчёта.
type reembedResponse struct {
	// Model — модель, которой считаются векторы.
	Model string `json:"model"`
	// Processed — сколько векторов пересчитано в этой порции.
	Processed int `json:"processed"`
	// Failed — сколько не получилось (нет лица на снимке, файл пропал).
	Failed int `json:"failed"`
	// Remaining — сколько ещё осталось.
	Remaining int `json:"remaining"`
	// KnownRemaining — из остатка эталоны справочника.
	KnownRemaining int `json:"known_remaining"`
	// FailedEarlier — сколько снимков уже пробовали пересчитать и не вышло:
	// лицо на снимке не нашлось. Такие записи не кружат в очереди и не
	// считаются в остатке.
	FailedEarlier int `json:"failed_earlier"`
}

// ReembedFaces пересчитывает векторы лиц указанной моделью.
//
// POST /api/v1/recognition/faces/reembed {"model": "buffalo_l", "limit": 30}
//
// Зачем: вектор — это координаты в пространстве конкретной модели. После
// смены набора insightface старые векторы остаются в базе, и сравнение
// «новый эталон против старого события» даёт случайные числа, неотличимые
// от результата: распознавание не падает, а молча перестаёт работать.
// Поэтому пересчитывать нужно всё, и по одной кнопке, а не по одному лицу
// через карточку.
//
// Модель называет оператор: бэкенд не знает, какой набор поднят в детекторе
// (это его файлы и его настройки), а придумывать имя за него — значит
// записать в базу метку, которая ничему не соответствует.
func (h *RecognitionHandler) ReembedFaces(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}
	if h.faceEmbedder == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "детектор лиц недоступен"})
		return
	}

	var req struct {
		Model string `json:"model"`
		Limit int    `json:"limit"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "укажите модель, которой считать векторы",
		})
		return
	}
	limit := req.Limit
	if limit <= 0 || limit > maxReembedBatch {
		limit = maxReembedBatch / 3
	}

	resp := reembedResponse{Model: model}

	// Эталоны идут первыми: их десятки, а не тысячи, и после пересчёта
	// справочник сразу работает с новой моделью — даже если события
	// пересчитать не успели.
	known, err := h.repo.KnownFacesForReembed(r.Context(), model, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for _, face := range known {
		embedding, crop, embedErr := h.embedSnapshot(r.Context(), face.PhotoPath)
		if embedErr != nil || len(embedding) == 0 {
			resp.Failed++
			continue
		}
		if saveErr := h.repo.SaveKnownFaceEmbedding(r.Context(), face.ID, embedding, model); saveErr != nil {
			resp.Failed++
			continue
		}
		// Заодно чиним эталонный снимок: если в справочнике лежал кадр
		// целиком (так его сохранял старый код), заменяем вырезанным
		// лицом. Иначе пересчёт векторов оставлял бы в справочнике
		// общий план камеры, где лица почти не видно.
		if len(crop) > 0 {
			if photoErr := h.saveReferencePhotoBytes(r.Context(), "faces", face.ID, crop); photoErr != nil {
				log.Warn().Err(photoErr).Msg("пересчёт лиц: не удалось заменить эталон вырезанным лицом")
			}
		}
		resp.Processed++
	}

	// Сколько событий осталось, считаем до порции: после порции часть
	// отвалится по «нет лица на снимке», и остаток стал бы неправдой.
	_, knownLeft, failedBefore, err := h.repo.FaceReembedPending(r.Context(), model)
	if err == nil {
		resp.KnownRemaining = knownLeft
		resp.FailedEarlier = failedBefore
	}

	budget := limit - resp.Processed
	if budget > 0 {
		events, listErr := h.repo.FaceEventsForReembed(r.Context(), model, budget)
		if listErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": listErr.Error()})
			return
		}
		for _, event := range events {
			embedding, _, embedErr := h.embedSnapshot(r.Context(), event.SnapshotPath)
			if embedErr != nil || len(embedding) == 0 {
				// Помечаем, чтобы этот снимок не возвращался в очередь
				// бесконечно: лицо на нём не находится, и повтор ничего не
				// изменит. Ошибку записи метки игнорируем — она хуже исходной.
				if markErr := h.repo.MarkEventFaceReembedFailed(r.Context(), event.EventID); markErr != nil {
					log.Warn().Err(markErr).Msg("пересчёт лиц: не удалось пометить снимок")
				}
				resp.Failed++
				continue
			}
			if saveErr := h.repo.SaveEventFaceEmbedding(r.Context(), event.EventID, embedding, model); saveErr != nil {
				resp.Failed++
				continue
			}
			resp.Processed++
		}
	}

	eventsLeft, knownLeft, failedBefore, err := h.repo.FaceReembedPending(r.Context(), model)
	if err == nil {
		resp.Remaining = eventsLeft
		resp.KnownRemaining = knownLeft
		resp.FailedEarlier = failedBefore
	}

	if resp.Failed > 0 {
		log.Warn().
			Str("model", model).
			Int("processed", resp.Processed).
			Int("failed", resp.Failed).
			Msg("пересчёт векторов лиц: часть снимков не дала вектора")
	}

	writeJSON(w, http.StatusOK, resp)
}

// FacesReembedStatus сообщает, сколько векторов осталось пересчитать.
//
// GET /api/v1/recognition/faces/reembed?model=buffalo_l
//
// Отдельно от POST, потому что вопрос «сколько осталось» задаётся и до
// нажатия кнопки: интерфейс показывает объём работы, а не предлагает
// запустить неизвестно что.
func (h *RecognitionHandler) FacesReembedStatus(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "справочник недоступен"})
		return
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "укажите модель: ?model=buffalo_l",
		})
		return
	}
	events, known, failed, err := h.repo.FaceReembedPending(r.Context(), model)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model":       model,
		"events":      events,
		"known_faces": known,
		"failed":      failed,
		"total":       events + known,
	})
}
