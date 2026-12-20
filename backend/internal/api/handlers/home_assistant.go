package handlers

import (
	"net/http"

	"github.com/nvr/backend/internal/service"
)

// HomeAssistantHandler — настройки связи с Home Assistant и список его
// сущностей для выбора в сценарии.
//
// Токен наружу не отдаётся: интерфейс видит только признак has_token и при
// сохранении формы без правки поля не затирает сохранённый токен.
type HomeAssistantHandler struct {
	svc *service.HomeAssistantService
}

func NewHomeAssistantHandler(svc *service.HomeAssistantService) *HomeAssistantHandler {
	return &HomeAssistantHandler{svc: svc}
}

// Get отдаёт адрес и признак «токен задан».
//
// GET /api/v1/settings/home-assistant
func (h *HomeAssistantHandler) Get(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.svc.Settings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":        cfg.URL,
		"has_token":  cfg.HasToken,
		"configured": cfg.URL != "" && cfg.HasToken,
	})
}

// Update сохраняет адрес и токен.
//
// PATCH /api/v1/settings/home-assistant  {"url": "...", "token": "..."}
//
// Пустой или замаскированный токен означает «не менять»: поле в интерфейсе
// не показывает сохранённое значение, и сохранение формы после правки
// только адреса не должно стирать токен.
func (h *HomeAssistantHandler) Update(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
		return
	}
	if isMaskedToken(req.Token) {
		req.Token = ""
	}
	cfg, err := h.svc.SaveSettings(r.Context(), service.HomeAssistantSettings{
		URL:   req.URL,
		Token: req.Token,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":        cfg.URL,
		"has_token":  cfg.HasToken,
		"configured": cfg.URL != "" && cfg.HasToken,
	})
}

// Test проверяет связь с Home Assistant.
//
// POST /api/v1/settings/home-assistant/test  {"url": "...", "token": "..."}
//
// Адрес и токен из запроса подставляются поверх сохранённых: оператор
// должен проверить только что введённые значения до сохранения.
func (h *HomeAssistantHandler) Test(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	_ = decodeJSONBody(r, &req)
	if isMaskedToken(req.Token) {
		req.Token = ""
	}
	n, err := h.svc.Ping(r.Context(), service.HomeAssistantSettings{
		URL:   req.URL,
		Token: req.Token,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entities": n})
}

// Entities отдаёт сущности Home Assistant для выбора в сценарии:
// реле, свет, ворота, кнопки, сценарии.
//
// GET /api/v1/home-assistant/entities
func (h *HomeAssistantHandler) Entities(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.Entities(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if items == nil {
		items = []service.HAEntity{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entities": items})
}
