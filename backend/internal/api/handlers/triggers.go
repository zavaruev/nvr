package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// TriggerHandler — приём внешних сигналов и настройка их источников.
type TriggerHandler struct {
	svc *service.TriggerService
}

func NewTriggerHandler(svc *service.TriggerService) *TriggerHandler {
	return &TriggerHandler{svc: svc}
}

// Hook принимает сигнал от внешней системы.
//
// Публичный маршрут: у реле и Home Assistant нет учётной записи на сервере.
// Вместо неё — подпись тела секретом конкретного источника: отзыв секрета
// отключает ровно одну интеграцию, не трогая остальные.
//
// POST /api/v1/hooks/{source}
// X-NVR-Signature: sha256=<hex>
// { "key": "gate_open", "note": "...", "at": "2026-12-11T10:00:00Z" }
func (h *TriggerHandler) Hook(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "приём сигналов недоступен"})
		return
	}
	source := strings.TrimSpace(chi.URLParam(r, "source"))
	if source == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "не указан источник"})
		return
	}

	// Ограничение размера: сигнал — это несколько десятков байт. Всё, что
	// сильно больше, — ошибка или злоупотребление.
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не прочитано"})
		return
	}

	if err := h.svc.VerifySignature(r.Context(), source, body, r.Header.Get("X-NVR-Signature")); err != nil {
		// 403, а не 401: учётных данных здесь нет, есть только секрет
		// источника. Разные коды помогают при отладке интеграции.
		log.Warn().Err(err).Str("source", source).Msg("внешний сигнал отклонён")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}

	var in service.TriggerInput
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
			return
		}
	}

	res, err := h.svc.Accept(r.Context(), source, in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// 202: событие создаётся асинхронно (запись клипа идёт после ответа).
	writeJSON(w, http.StatusAccepted, res)
}

// Signal принимает сигнал от системы, у которой есть учётная запись.
//
// Зачем второй адрес рядом с публичным /hooks. Подпись секретом нужна там,
// где учётной записи нет: у реле, у датчика. Home Assistant учётную запись
// имеет, и хранить в конфигурации панели ещё и секрет значило бы показать
// его всем, кто откроет панель. Здесь достаточно токена сессии, а правило
// остаётся тем же — сигнал создаёт событие, клип и срабатывает в правилах.
//
// POST /api/v1/security/signals/{source}
// { "key": "leak", "note": "протечка в подвале" }
func (h *TriggerHandler) Signal(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "приём сигналов недоступен"})
		return
	}
	source := strings.TrimSpace(chi.URLParam(r, "source"))
	if source == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "не указан источник"})
		return
	}

	var in service.TriggerInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}

	res, err := h.svc.Accept(r.Context(), source, in)
	if err != nil {
		// Отказ пишем в журнал сервера, а не только в ответ. Отправитель —
		// чужая система, её журнал оператор не смотрит: без этой строки
		// «сигнал не дошёл» выглядит как «сигнала не было», и причину
		// (ключ не разрешён для источника) искать негде.
		log.Warn().Err(err).Str("source", source).Str("key", in.Key).
			Msg("сигнал с учётной записью отклонён")
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// Sources отдаёт список источников.
// GET /api/v1/security/triggers
func (h *TriggerHandler) Sources(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.Sources(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": items})
}

// SaveSource создаёт или правит источник.
// PUT /api/v1/security/triggers/{code}
func (h *TriggerHandler) SaveSource(w http.ResponseWriter, r *http.Request) {
	var req service.TriggerSourceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "тело запроса не разобрано"})
		return
	}
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	item, err := h.svc.SaveSource(r.Context(), code, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// DeleteSource удаляет источник.
// DELETE /api/v1/security/triggers/{code}
func (h *TriggerHandler) DeleteSource(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteSource(r.Context(), chi.URLParam(r, "code")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Events отдаёт последние принятые сигналы.
// GET /api/v1/security/trigger-events?limit=
func (h *TriggerHandler) Events(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := h.svc.Recent(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
