package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

// SecurityRulesHandler — правила охраны: условия и действия.
type SecurityRulesHandler struct {
	engine *service.SecurityRuleEngine
}

func NewSecurityRulesHandler(engine *service.SecurityRuleEngine) *SecurityRulesHandler {
	return &SecurityRulesHandler{engine: engine}
}

// List отдаёт правила.
// GET /api/v1/security/rules
func (h *SecurityRulesHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "правила недоступны"})
		return
	}
	items, err := h.engine.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if items == nil {
		items = []domain.SecurityRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": items})
}

// Save создаёт или правит правило.
// PUT /api/v1/security/rules/{id}   (id = "new")
func (h *SecurityRulesHandler) Save(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "правила недоступны"})
		return
	}
	var rule domain.SecurityRule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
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

	saved, err := h.engine.SaveRule(r.Context(), id, rule)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// Hits отдаёт историю сработок правил: когда, по какому кадру и что
// правило сделало.
// GET /api/v1/security/hits?rule_id=&limit=
func (h *SecurityRulesHandler) Hits(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "история сработок недоступна"})
		return
	}
	// Без rule_id — история по всем правилам: вопрос «что вообще сработало
	// ночью» оператор задаёт чаще, чем историю одного правила.
	ruleID := uuid.Nil
	if raw := strings.TrimSpace(r.URL.Query().Get("rule_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rule_id"})
			return
		}
		ruleID = parsed
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}
	items, err := h.engine.Hits(r.Context(), ruleID, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if items == nil {
		items = []domain.SecurityRuleHit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": items})
}

// Rejects отдаёт последние пропуски сценариев: события, которые подходили
// правилу по всем условиям, но отсеклись порогом уверенности/похожести или
// паузой. Отвечает на «лицо распознали, почему сценарий не сработал».
// GET /api/v1/security/rejects?rule_id=&limit=
func (h *SecurityRulesHandler) Rejects(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "правила недоступны"})
		return
	}
	ruleID := uuid.Nil
	if raw := strings.TrimSpace(r.URL.Query().Get("rule_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rule_id"})
			return
		}
		ruleID = parsed
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}
	items := h.engine.Rejects(ruleID, limit)
	if items == nil {
		items = []domain.SecurityRuleReject{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rejects": items})
}

// Delete удаляет правило.
// DELETE /api/v1/security/rules/{id}
func (h *SecurityRulesHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "правила недоступны"})
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if err := h.engine.DeleteRule(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
