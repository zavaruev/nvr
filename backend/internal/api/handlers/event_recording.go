package handlers

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
)

// ByEvent отдаёт запись, внутри которой произошло событие.
//
// Нужно мобильному приложению: человек нажимает на событие в ленте и хочет
// увидеть видео этого момента, а не только снимок. Связи «событие →
// запись» в базе нет: клип собирается по тревоге, и его границы известны
// только по времени. Поэтому ищем запись камеры, в которую попало время
// события.
//
// Ответ тот же, что у GET /recordings/{id}: приложение уже умеет его
// показывать и перематывать на нужную секунду.
func (h *RecordingHandler) ByEvent(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный идентификатор"})
		return
	}

	var cameraID uuid.UUID
	var ts time.Time
	err = h.db.QueryRow(r.Context(),
		`SELECT camera_id, timestamp FROM detection_events WHERE id = $1`, id).
		Scan(&cameraID, &ts)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "событие не найдено"})
		return
	}

	// Камера скрыта от этого пользователя — отвечаем так же, как на
	// несуществующее событие: иначе по разнице ответов можно перечислить
	// парк.
	if h.guard != nil && !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "событие не найдено"})
		return
	}

	var rec domain.Recording
	var triggersJSON []byte
	err = h.db.QueryRow(r.Context(),
		`SELECT r.id, r.camera_id, COALESCE(c.name,'') AS camera_name,
		        r.start_time, r.end_time,
		        EXTRACT(EPOCH FROM (r.end_time - r.start_time))::float AS duration,
		        r.file_path, r.file_size, COALESCE(r.resolution,'') AS resolution,
		        COALESCE(r.codec,'') AS codec, r.event_triggered,
		        COALESCE(r.metadata,'{}') AS metadata,
		        COALESCE(r.trigger_type,'') AS trigger_type,
		        COALESCE(r.trigger_detail,'') AS trigger_detail,
		        COALESCE(r.triggers, '[]') AS triggers, r.protected
		   FROM recordings r
		   LEFT JOIN cameras c ON c.id = r.camera_id
		  WHERE r.camera_id = $1
		    AND r.start_time <= $2
		    AND r.end_time >= $2
		  ORDER BY r.start_time DESC
		  LIMIT 1`, cameraID, ts).
		Scan(
			&rec.ID, &rec.CameraID, &rec.CameraName, &rec.StartTime, &rec.EndTime,
			&rec.Duration, &rec.FilePath, &rec.FileSize,
			&rec.Resolution, &rec.Codec, &rec.EventTriggered, &rec.Metadata,
			&rec.TriggerType, &rec.TriggerDetail, &triggersJSON, &rec.Protected,
		)
	if err != nil {
		// Событие есть, а записи за это время нет: не велось или клип уже
		// удалён по сроку хранения. Это не ошибка сервера.
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "записи за это событие нет",
		})
		return
	}

	writeJSON(w, http.StatusOK, recordingResponse(rec, h.signedURL(rec.FilePath)))
}
