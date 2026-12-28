package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

var validate = validator.New()

type CameraHandler struct {
	svc *service.CameraService
	// access — что видно тому, кто пришёл. Список камер и карточка камеры
	// отдают только разрешённое: сейчас любой вошедший видит весь парк.
	access *service.CameraAccessService
	// streams — внешние RTSP-адреса для нативных клиентов. nil означает
	// «внешний доступ не настроен»: тогда `?streams=1` ничего не добавляет.
	streams *service.ExternalRTSPService
}

// WithStreams подключает источник внешних RTSP-адресов.
//
// Нужен запросу `GET /api/v1/cameras?streams=1`: клиент вроде OpenIPC Viewer
// получает готовые адреса main/sub сразу со списком камер, а не собирает
// порт, номер канала и учётные данные сам.
func (h *CameraHandler) WithStreams(s *service.ExternalRTSPService) *CameraHandler {
	h.streams = s
	return h
}

func NewCameraHandler(svc *service.CameraService) *CameraHandler {
	return &CameraHandler{svc: svc}
}

// WithAccess подключает проверку доступа.
func (h *CameraHandler) WithAccess(access *service.CameraAccessService) *CameraHandler {
	h.access = access
	return h
}

func (h *CameraHandler) List(w http.ResponseWriter, r *http.Request) {
	cameras, err := h.svc.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	cameras = h.filter(r, cameras)
	if cameras == nil {
		cameras = []domain.Camera{}
	}
	for i := range cameras {
		sanitizeCamera(&cameras[i])
	}

	// ?streams=1 — добавить готовые внешние RTSP-адреса. По умолчанию их нет:
	// в адресах лежит пароль внешнего доступа, и в обычном списке камер ему
	// не место.
	if wantsStreams(r) {
		h.attachStreams(r, cameras)
	}
	writeJSON(w, http.StatusOK, cameras)
}

// wantsStreams сообщает, просили ли внешние адреса потоков.
//
// Принимаем и `1`, и `true`: клиенты пишут по-разному, а ошибку в этом
// месте замечают уже на своей стороне.
func wantsStreams(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("streams"))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// attachStreams добавляет камерам внешние RTSP-адреса.
//
// Адрес сервера берём из запроса (Host): у машины может быть несколько
// адресов, и угадать тот, по которому клиент к ней пришёл, нельзя.
func (h *CameraHandler) attachStreams(r *http.Request, cameras []domain.Camera) {
	if h.streams == nil {
		return
	}
	serverIP := r.Host
	if idx := strings.LastIndex(serverIP, ":"); idx > 0 && !strings.Contains(serverIP[idx:], "]") {
		serverIP = serverIP[:idx]
	}
	user, pass := h.streams.PublicUsername(), h.streams.PublicPassword()
	for i := range cameras {
		cam := &cameras[i]
		if cam.ChannelNumber == nil {
			// Камера не опубликована наружу: адреса не существует, и пустую
			// ссылку отдавать нельзя — клиент решил бы, что поток сломан.
			continue
		}
		channel := *cam.ChannelNumber
		cam.Stream = &domain.CameraStreamInfo{
			Port:     service.ExternalRTSPPort,
			Channel:  channel,
			Username: user,
			Password: pass,
			MainURL: service.EmbedCredentials(
				fmt.Sprintf("rtsp://%s:%d%s", serverIP, service.ExternalRTSPPort,
					h.streams.PublicationURL(channel, "main")), user, pass),
			SubURL: service.EmbedCredentials(
				fmt.Sprintf("rtsp://%s:%d%s", serverIP, service.ExternalRTSPPort,
					h.streams.PublicationURL(channel, "sub")), user, pass),
		}
	}
}

// filter оставляет только разрешённые камеры.
func (h *CameraHandler) filter(r *http.Request, cameras []domain.Camera) []domain.Camera {
	if h.access == nil {
		// Проверка не собрана — ошибаемся в сторону отказа: невидимый
		// парк заметят сразу, а чужой показ — не сразу или никогда.
		log.Error().Msg("проверка доступа к камерам не настроена")
		return []domain.Camera{}
	}
	visible, err := h.access.FilterCameras(r.Context(), middleware.UserFromContext(r.Context()), cameras)
	if err != nil {
		log.Error().Err(err).Msg("не удалось проверить доступ к камерам")
		return []domain.Camera{}
	}
	return visible
}

func (h *CameraHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	cam, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}

	// Скрытая камера отвечает тем же «не найдена», что и несуществующая:
	// по разнице ответов можно было бы перечислить весь парк.
	if !h.allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}

	sanitizeCamera(cam)
	writeJSON(w, http.StatusOK, cam)
}

// allows проверяет доступ к камере или отказывает, если проверка не собрана.
func (h *CameraHandler) allows(r *http.Request, id uuid.UUID) bool {
	if h.access == nil {
		log.Error().Msg("проверка доступа к камерам не настроена")
		return false
	}
	return h.access.Allows(r.Context(), middleware.UserFromContext(r.Context()), id)
}

func (h *CameraHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateCameraRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	if err := validate.Struct(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := domain.ValidateCameraTimezone(req.Timezone); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "timezone: " + err.Error()})
		return
	}

	cam, err := h.svc.Create(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sanitizeCamera(cam)
	writeJSON(w, http.StatusCreated, cam)
}

func (h *CameraHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req domain.UpdateCameraRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	if req.OSD != nil {
		if err := domain.ValidateCameraOSD(*req.OSD); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "osd: " + err.Error()})
			return
		}
	}
	if req.Timezone != nil {
		if err := domain.ValidateCameraTimezone(*req.Timezone); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "timezone: " + err.Error()})
			return
		}
	}

	cam, err := h.svc.Update(r.Context(), id, req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sanitizeCamera(cam)
	writeJSON(w, http.StatusOK, cam)
}

// sanitizeCamera убирает из ответа учётные данные камеры.
//
// Поле settings хранит логин и пароль для RTSP, а пароли также часто
// вписаны прямо в rtsp_url/main_stream/sub_stream (в виде user:pass@ или
// параметра password=). После сохранения камеры маскируем их значением
// *****, чтобы пароли не утекали в интерфейс и сетевые ответы.
func sanitizeCamera(cam *domain.Camera) {
	if cam == nil {
		return
	}
	cam.RTSPUrl = service.MaskRTSPURL(cam.RTSPUrl)
	cam.MainStream = service.MaskRTSPURL(cam.MainStream)
	cam.SubStream = service.MaskRTSPURL(cam.SubStream)
	if cam.Settings == nil {
		return
	}
	if p, ok := cam.Settings["password"].(string); ok && p != "" {
		cam.Settings["has_password"] = true
	}
	// Токен MCP камеры — такой же секрет, как пароль: он даёт смотреть
	// камерой и управлять её головой. Наружу — только признак.
	if t := domain.CameraMCPToken(cam.Settings); t != "" {
		cam.Settings["has_mcp_token"] = true
	}
	delete(cam.Settings, domain.CameraMCPKey)
	delete(cam.Settings, "username")
	delete(cam.Settings, "password")
}

// StreamParams отдаёт фактические параметры потоков камеры: разрешение,
// кодек и частоту кадров.
// GET /api/v1/cameras/{id}/stream-params
//
// Значения измеряются по самому потоку, а не берутся из настроек камеры:
// в настройках они могут быть пустыми (Majestic: fps=0 — «как у сенсора»)
// или вообще недоступными (Hikvision, Vivotek, Beward мы настраивать не
// умеем), а оператору нужно видеть то, что реально уходит в архив.
func (h *CameraHandler) StreamParams(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if !h.allows(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}

	res, err := h.svc.StreamParams(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ProbeStream проверяет RTSP-адрес до сохранения камеры или при редактировании.
// POST /api/v1/cameras/probe-stream
//
// Тело: {rtsp_url, username, password, camera_id}. Если передан camera_id
// существующей камеры (или пришла маска ***** без camera_id — например, со
// старой вкладки браузера), маска ***** восстанавливается из сохранённых
// данных доступной пользователю камеры на сервере.
func (h *CameraHandler) ProbeStream(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RTSPURL  string `json:"rtsp_url"`
		Username string `json:"username"`
		Password string `json:"password"`
		CameraID string `json:"camera_id,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}

	var matchedCam *domain.Camera
	if req.CameraID != "" {
		id, err := uuid.Parse(req.CameraID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid camera_id"})
			return
		}
		cam, err := h.svc.Get(r.Context(), id)
		if err != nil || !h.allows(r, id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
			return
		}
		matchedCam = cam
	} else if strings.Contains(req.RTSPURL, service.RTSPPasswordMask) || req.Password == service.RTSPPasswordMask {
		// Старый кэшированный JS-бандл или скопированная ссылка могут прийти без
		// camera_id: подбираем доступную пользователю камеру по маске или host:port,
		// чтобы буквальные звёздочки ***** не ушли в ffprobe и не вызвали 401.
		matchedCam = h.findCameraForMaskedProbe(r, req.RTSPURL)
	}

	if matchedCam != nil {
		req.RTSPURL, req.Username, req.Password = resolveProbeCredentials(matchedCam, req.RTSPURL, req.Username, req.Password)
	}
	if req.Password == service.RTSPPasswordMask {
		// Если камера не найдена, не передаём буквальную маску как пароль.
		req.Password = ""
	}

	probeURL := service.EmbedCredentials(req.RTSPURL, req.Username, req.Password)
	// Всегда 200: неудача проверки — это результат, а не ошибка сервера,
	// иначе фронтенд покажет тост вместо пояснения под полем.
	writeJSON(w, http.StatusOK, h.svc.ProbeStream(probeURL))
}

func (h *CameraHandler) findCameraForMaskedProbe(r *http.Request, rtspURL string) *domain.Camera {
	cameras, err := h.svc.List(r.Context())
	if err != nil {
		return nil
	}
	visible := h.filter(r, cameras)
	return matchCameraForMaskedProbe(visible, rtspURL)
}

func cameraHasSavedPassword(cam *domain.Camera) bool {
	if cam == nil {
		return false
	}
	if service.ExtractCameraRTSPPassword(cam.MainStream, cam.SubStream, cam.RTSPUrl) != "" {
		return true
	}
	if cam.Settings != nil {
		if p, ok := cam.Settings["password"].(string); ok && p != "" && p != service.RTSPPasswordMask {
			return true
		}
	}
	return false
}

// matchCameraForMaskedProbe ищет камеру по замаскированному URL сначала по
// точному совпадению маски, а затем по host:port (на случай смены пути потока).
func matchCameraForMaskedProbe(cameras []domain.Camera, rtspURL string) *domain.Camera {
	trimmed := strings.TrimSpace(rtspURL)
	if trimmed != "" {
		for i := range cameras {
			c := &cameras[i]
			if !cameraHasSavedPassword(c) {
				continue
			}
			if trimmed == service.MaskRTSPURL(strings.TrimSpace(c.MainStream)) ||
				trimmed == service.MaskRTSPURL(strings.TrimSpace(c.SubStream)) ||
				trimmed == service.MaskRTSPURL(strings.TrimSpace(c.RTSPUrl)) {
				return c
			}
		}
		for i := range cameras {
			c := &cameras[i]
			if !cameraHasSavedPassword(c) {
				continue
			}
			if service.SameRTSPHostPort(trimmed, c.MainStream) ||
				service.SameRTSPHostPort(trimmed, c.SubStream) ||
				service.SameRTSPHostPort(trimmed, c.RTSPUrl) {
				return c
			}
		}
	}
	return nil
}

// resolveProbeCredentials восстанавливает замаскированный пароль при проверке
// потока уже сохранённой камеры, подбирая источник пароля по совпадению URL.
func resolveProbeCredentials(cam *domain.Camera, rtspURL, username, password string) (string, string, string) {
	rtspURL = strings.TrimSpace(rtspURL)
	if cam == nil {
		return rtspURL, username, password
	}
	var storedUser, storedPass string
	if cam.Settings != nil {
		if u, ok := cam.Settings["username"].(string); ok {
			storedUser = u
		}
		if p, ok := cam.Settings["password"].(string); ok {
			storedPass = p
		}
	}

	fallbackPass := service.ExtractCameraRTSPPassword(cam.MainStream, cam.SubStream, cam.RTSPUrl)
	if fallbackPass == "" {
		fallbackPass = storedPass
	}

	if password != "" && password != service.RTSPPasswordMask {
		// Оператор явно ввёл новый пароль в поле «Пароль»: подставляем именно
		// его вместо маски ***** в URL, не возвращая старый пароль камеры.
		rtspURL = service.RestoreMaskedRTSPPassword(rtspURL, "", password)
	} else {
		// Выбираем наиболее подходящий сохранённый URL (на случай разных паролей у main и sub).
		matchedOld := cam.MainStream
		switch rtspURL {
		case service.MaskRTSPURL(strings.TrimSpace(cam.SubStream)):
			matchedOld = cam.SubStream
		case service.MaskRTSPURL(strings.TrimSpace(cam.RTSPUrl)):
			matchedOld = cam.RTSPUrl
		}
		rtspURL = service.RestoreMaskedRTSPPassword(rtspURL, matchedOld, fallbackPass)
	}

	if username == "" && storedUser != "" {
		username = storedUser
	}
	passFallback := storedPass
	if passFallback == "" {
		passFallback = fallbackPass
	}
	if (password == "" || password == service.RTSPPasswordMask) && passFallback != "" {
		password = passFallback
	}
	return rtspURL, username, password
}

func (h *CameraHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	if err := h.svc.Delete(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusNoContent, nil)
}

// RestartStreamer перезапускает стример камеры (Majestic на OpenIPC).
// POST /api/v1/cameras/{id}/restart-streamer
func (h *CameraHandler) RestartStreamer(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	res, err := h.svc.RestartStreamer(r.Context(), id)
	if err != nil {
		// Ошибка выполнения на камере — не ошибка нашего сервера,
		// поэтому 502 и понятное сообщение.
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "failed to restart streamer",
			"details": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// RecreateStream принудительно пересоздаёт поток камеры в go2rtc.
//
// POST /api/v1/cameras/{id}/recreate-stream
//
// Отличие от restart-streamer: тот перезапускает стример НА КАМЕРЕ по SSH,
// а этот — путь в медиасервере. Понадобился потому, что автоматическое
// восстановление не трогает путь, который существует, но не имеет источника:
// камера при этом числится offline и без ручного вмешательства не поднимется.
func (h *CameraHandler) RecreateStream(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	res, err := h.svc.RecreateStream(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	res.ElapsedMS = res.Elapsed.Milliseconds()
	writeJSON(w, http.StatusOK, res)
}

// GetNTPTime возвращает состояние времени камеры: какие серверы прописаны,
// берёт ли она время у нас, совпадает ли время с серверным.
//
// GET /api/v1/cameras/{id}/ntp
func (h *CameraHandler) GetNTPTime(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	st, err := h.svc.NTPStatus(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "failed to read camera time",
			"details": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// ApplyNTPTime переводит камеру на наш сервер времени.
//
// POST /api/v1/cameras/{id}/ntp
func (h *CameraHandler) ApplyNTPTime(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	// Тело может быть пустым: тогда применяются серверы по умолчанию,
	// и оператору не нужно вводить их руками для каждой камеры.
	var req service.NTPConfig
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
			return
		}
	}
	if len(req.Servers) == 0 {
		req = service.DefaultNTPConfig(h.svc.ServerIP())
	}

	st, err := h.svc.ApplyNTP(r.Context(), id, req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "failed to apply time settings",
			"details": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Reboot перезагружает камеру.// POST /api/v1/cameras/{id}/reboot
func (h *CameraHandler) Reboot(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	res, err := h.svc.RebootCamera(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "failed to reboot camera",
			"details": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
