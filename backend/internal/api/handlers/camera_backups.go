package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/service"
)

// CameraBackupHandler — резервные копии настроек камер.
//
// Отдельный обработчик от прошивок, хотя кнопки стоят рядом: здесь предмет
// другой — снимок конфигурации камеры. Связь одна: перед обновлением
// прошивки копия обязательна, потому что обновление может сбросить
// настройки.
type CameraBackupHandler struct {
	svc *service.CameraBackupService
}

func NewCameraBackupHandler(svc *service.CameraBackupService) *CameraBackupHandler {
	return &CameraBackupHandler{svc: svc}
}

// List отдаёт список резервных копий камеры.
//
// GET /api/v1/cameras/{id}/backups
func (h *CameraBackupHandler) List(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	list, err := h.svc.List(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// Create снимает резервную копию настроек камеры.
//
// POST /api/v1/cameras/{id}/backups
func (h *CameraBackupHandler) Create(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	b, err := h.svc.Create(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

// Restore восстанавливает настройки камеры из резервной копии.
//
// POST /api/v1/cameras/{id}/backups/{name}/restore
func (h *CameraBackupHandler) Restore(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	if err := h.svc.Restore(r.Context(), id, chi.URLParam(r, "name")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restored": true})
}

// Delete удаляет резервную копию.
//
// DELETE /api/v1/cameras/{id}/backups/{name}
func (h *CameraBackupHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	if err := h.svc.Delete(id, chi.URLParam(r, "name")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
