package handlers

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

// SecuritySchedulesHandler — расписание переключения режимов охраны.
type SecuritySchedulesHandler struct {
	scheduler *service.SecurityScheduler
}

func NewSecuritySchedulesHandler(scheduler *service.SecurityScheduler) *SecuritySchedulesHandler {
	return &SecuritySchedulesHandler{scheduler: scheduler}
}

// List отдаёт интервалы расписания.
// GET /api/v1/security/schedules
func (h *SecuritySchedulesHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "расписание недоступно"})
		return
	}
	items, err := h.scheduler.Schedules(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if items == nil {
		items = []domain.SecuritySchedule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": items})
}

// Save создаёт или правит интервал.
// PUT /api/v1/security/schedules/{id}   (id = "new")
func (h *SecuritySchedulesHandler) Save(w http.ResponseWriter, r *http.Request) {
	if h.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "расписание недоступно"})
		return
	}
	var req domain.SecurityScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}

	var id uuid.UUID
	if raw := chi.URLParam(r, "id"); raw != "" && raw != "new" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
			return
		}
		id = parsed
	}

	saved, err := h.scheduler.SaveSchedule(r.Context(), id, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// Delete удаляет интервал.
// DELETE /api/v1/security/schedules/{id}
func (h *SecuritySchedulesHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if h.scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "расписание недоступно"})
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.scheduler.DeleteSchedule(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
