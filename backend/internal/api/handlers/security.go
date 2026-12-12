package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// SecurityHandler — режимы охраны, зоны и журнал переключений.
type SecurityHandler struct {
	svc *service.SecurityService
}

func NewSecurityHandler(svc *service.SecurityService) *SecurityHandler {
	return &SecurityHandler{svc: svc}
}

// Overview отдаёт состояние охраны: режим, режимы, зоны и камеры под охраной.
// GET /api/v1/security/overview
func (h *SecurityHandler) Overview(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "охрана недоступна"})
		return
	}
	ov, err := h.svc.Overview(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ov)
}

// SetMode переключает режим охраны.
// POST /api/v1/security/mode
func (h *SecurityHandler) SetMode(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "охрана недоступна"})
		return
	}
	var req domain.SecuritySwitchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}

	// Автор переключения попадает в журнал: это единственный способ потом
	// ответить на вопрос «кто снял с охраны ночью».
	by := "api"
	if u := middleware.UserFromContext(r.Context()); u != nil {
		by = "user:" + u.ID.String()
	}

	if err := h.svc.SetMode(r.Context(), req.Mode, by, req.Reason); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ov, err := h.svc.Overview(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	log.Info().Str("mode", req.Mode).Str("by", by).Msg("охрана: переключение из интерфейса")
	writeJSON(w, http.StatusOK, ov)
}

// Modes отдаёт список режимов.
// GET /api/v1/security/modes
func (h *SecurityHandler) Modes(w http.ResponseWriter, r *http.Request) {
	modes, err := h.svc.Modes(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"modes": modes})
}

// SaveMode создаёт или правит режим.
// PUT /api/v1/security/modes/{code}
//
// Код в пути: для системных режимов он известен заранее, для нового —
// приходит как "new", а настоящий код сервер собирает из названия.
func (h *SecurityHandler) SaveMode(w http.ResponseWriter, r *http.Request) {
	var req domain.SecurityModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" || code == "new" {
		code = service.SecurityCode(req.Name)
	}

	mode, err := h.svc.SaveMode(r.Context(), code, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, mode)
}

// DeleteMode удаляет пользовательский режим.
// DELETE /api/v1/security/modes/{code}
func (h *SecurityHandler) DeleteMode(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if err := h.svc.DeleteMode(r.Context(), code); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Zones отдаёт список зон.
// GET /api/v1/security/zones
func (h *SecurityHandler) Zones(w http.ResponseWriter, r *http.Request) {
	zones, err := h.svc.Zones(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"zones": zones})
}

// SaveZone создаёт или правит зону.
// PUT /api/v1/security/zones/{id}   (id = "new" для создания)
func (h *SecurityHandler) SaveZone(w http.ResponseWriter, r *http.Request) {
	var req domain.SecurityZoneRequest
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

	zone, err := h.svc.SaveZone(r.Context(), id, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, zone)
}

// DeleteZone удаляет зону.
// DELETE /api/v1/security/zones/{id}
func (h *SecurityHandler) DeleteZone(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.svc.DeleteZone(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Log отдаёт журнал переключений.
// GET /api/v1/security/log?limit=
func (h *SecurityHandler) Log(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := h.svc.Log(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
