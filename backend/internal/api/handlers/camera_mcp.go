package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// CameraMCPHandler — MCP-доступ к камере OpenIPC из карточки камеры.
//
// Включение здесь означает две вещи: на самой камере включается её
// MCP-сервер (mcp.enabled) и выпускается токен, который мы храним у себя.
// Токен наружу не отдаётся: внешний ассистент получает инструменты камеры
// через наш /mcp, а не ходит на камеру со своим ключом.
type CameraMCPHandler struct {
	svc    *service.CameraMCPService
	access *service.CameraAccessService
}

func NewCameraMCPHandler(svc *service.CameraMCPService) *CameraMCPHandler {
	return &CameraMCPHandler{svc: svc}
}

func (h *CameraMCPHandler) WithAccess(access *service.CameraAccessService) *CameraMCPHandler {
	h.access = access
	return h
}

// Get отдаёт состояние MCP на камере: поддерживает ли прошивка, включён ли,
// есть ли у нас токен и какие инструменты камера предлагает.
//
// GET /api/v1/cameras/{id}/mcp
func (h *CameraMCPHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, ok := h.cameraID(w, r)
	if !ok {
		return
	}
	if !h.allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	st, err := h.svc.State(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Enable включает MCP на камере и выпускает токен.
//
// POST /api/v1/cameras/{id}/mcp/enable
func (h *CameraMCPHandler) Enable(w http.ResponseWriter, r *http.Request) {
	id, ok := h.cameraID(w, r)
	if !ok {
		return
	}
	if !h.allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	st, err := h.svc.Enable(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Ответ — уже новое состояние: интерфейсу не нужно спрашивать повторно.
	writeJSON(w, http.StatusOK, st)
}

// Disable выключает MCP на камере и отзывает токен.
//
// DELETE /api/v1/cameras/{id}/mcp
func (h *CameraMCPHandler) Disable(w http.ResponseWriter, r *http.Request) {
	id, ok := h.cameraID(w, r)
	if !ok {
		return
	}
	if !h.allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	st, err := h.svc.Disable(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *CameraMCPHandler) cameraID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return uuid.Nil, false
	}
	return id, true
}

// allows проверяет доступ к камере: MCP даёт живой кадр, и правило доступа к
// камерам действует так же, как для просмотра.
func (h *CameraMCPHandler) allows(r *http.Request, id uuid.UUID) bool {
	if h.access == nil {
		log.Error().Msg("проверка доступа к камерам не настроена")
		return false
	}
	return h.access.Allows(r.Context(), middleware.UserFromContext(r.Context()), id)
}
