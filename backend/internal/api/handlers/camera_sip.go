package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/service"
)

// CameraSIPHandler — SIP на камере OpenIPC: состояние и перевод на наш сервер.
//
// Отдельный обработчик от домофонии, хотя речь про SIP: там заводят линии и
// группы, здесь — конкретная камера и то, что у неё прописано в Majestic.
type CameraSIPHandler struct {
	svc *service.CameraSIPService
}

func NewCameraSIPHandler(svc *service.CameraSIPService) *CameraSIPHandler {
	return &CameraSIPHandler{svc: svc}
}

// Status отдаёт состояние SIP на камере и её линию в нашей телефонной сети.
//
// GET /api/v1/cameras/{id}/sip
func (h *CameraSIPHandler) Status(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	st, err := h.svc.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Enable переводит камеру на наш SIP-сервер: заводит линию, если её нет,
// прописывает реквизиты в камеру и перезапускает Majestic.
//
// POST /api/v1/cameras/{id}/sip/enable
func (h *CameraSIPHandler) Enable(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	st, err := h.svc.Enable(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Ответ — уже новое состояние: интерфейсу не нужно спрашивать его
	// повторно, а оператор сразу видит, что регистрация есть.
	writeJSON(w, http.StatusOK, st)
}
