package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// AudioHandler — звук с камер: настройки, состояния и события аудиодетекции.
type AudioHandler struct {
	repo  *postgres.AudioRepo
	audio *service.AudioService
	// cameraURL отдаёт RTSP-адрес камеры: по нему определяется аудиокодек.
	// Задаётся функцией, чтобы не тянуть сюда сервис камер целиком.
	cameraURL func(cameraID uuid.UUID) string
	// backchannelURL отдаёт ПРЯМОЙ адрес камеры (без go2rtc).
	//
	// Обратный канал нельзя проверить через go2rtc: он объявляет в SDP
	// только `a=recvonly`, даже когда сам принимает звук по источнику с
	// `#backchannel=1`. Из-за этого камера с работающим динамиком
	// (OpenIPC/Majestic, 192.168.1.121) считалась камерой без него.
	backchannelURL func(cameraID uuid.UUID) string
	// cameraInfo отдаёт камеру: для подключения к голосовому шлюзу нужны её
	// имя (оно же имя комнаты) и признак «включена». nil в тестах означает
	// «источника нет» — проверки, которым нужна камера, тогда пропускаются.
	cameraInfo func(context.Context, uuid.UUID) (*domain.Camera, error)
	// streamAlias регистрирует имя комнаты в go2rtc. Шлюз читает поток по
	// имени комнаты, поэтому включение без алиаса подняло бы комнату
	// против несуществующего потока.
	streamAlias func(context.Context, uuid.UUID, string) error
}

func NewAudioHandler(repo *postgres.AudioRepo, audio *service.AudioService) *AudioHandler {
	return &AudioHandler{repo: repo, audio: audio}
}

// WithCameraSource подключает источник адресов камер для определения кодека.
func (h *AudioHandler) WithCameraSource(fn func(cameraID uuid.UUID) string) *AudioHandler {
	h.cameraURL = fn
	return h
}

// WithBackchannelSource подключает источник прямых адресов для проверки
// обратного аудиоканала.
func (h *AudioHandler) WithBackchannelSource(fn func(cameraID uuid.UUID) string) *AudioHandler {
	h.backchannelURL = fn
	return h
}

// WithCameraInfo подключает поиск камеры по id: правила подключения к
// голосовому шлюзу проверяют её имя и состояние.
func (h *AudioHandler) WithCameraInfo(fn func(context.Context, uuid.UUID) (*domain.Camera, error)) *AudioHandler {
	h.cameraInfo = fn
	return h
}

// WithStreamAlias подключает регистрацию комнаты в go2rtc перед включением
// камеры в голосовом шлюзе.
func (h *AudioHandler) WithStreamAlias(fn func(context.Context, uuid.UUID, string) error) *AudioHandler {
	h.streamAlias = fn
	return h
}

// directURL возвращает прямой адрес камеры, а если его нет — общий адрес.
//
// Запасной вариант нужен, чтобы не отключить проверку целиком на установках,
// где прямой адрес недоступен: тогда поведение остаётся прежним.
func (h *AudioHandler) directURL(id uuid.UUID) string {
	if h.backchannelURL != nil {
		if u := h.backchannelURL(id); u != "" {
			return u
		}
	}
	if h.cameraURL != nil {
		return h.cameraURL(id)
	}
	return ""
}

// GetSettings возвращает настройки звука камеры.
// GET /api/v1/cameras/{id}/audio
func (h *AudioHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	s, err := h.repo.GetSettings(r.Context(), id)
	if err != nil {
		// Удалённая камера — не ошибка сервера: клиент по 404 понимает,
		// что камеру надо назначить заново.
		if errors.Is(err, postgres.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "камера не найдена"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// UpdateSettings изменяет настройки звука камеры.
// PATCH /api/v1/cameras/{id}/audio
func (h *AudioHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var req domain.UpdateAudioSettingsRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if err := validateAudioSettings(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := validateVoiceGatewaySettings(req.VoiceGatewaySettings); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Подключение к голосовому шлюзу требует живой камеры: шлюз поднимает
	// комнату по её потоку, имени и микрофону. Выключенная камера отвечает
	// 409 (это состояние, а не ошибка запроса), остальные нарушения — 400.
	// Интерфейс блокирует галочку заранее, но блокировка в UI ничего не
	// доказывает: правило живёт здесь.
	if req.VoiceGatewayEnabled != nil && *req.VoiceGatewayEnabled && h.cameraInfo != nil {
		cam, err := h.cameraInfo(r.Context(), id)
		if err != nil || cam == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "камера не найдена"})
			return
		}
		if !cam.Enabled {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "камера выключена: включите её, чтобы подключить голосовой шлюз",
			})
			return
		}
		// Микрофон: присланное значение важнее сохранённого, а сохранённое
		// читаем без создания строки.
		hasMic := false
		if req.HasMicrophone != nil {
			hasMic = *req.HasMicrophone
		} else if cur, _ := h.repo.GetSettingsIfExists(r.Context(), id); cur != nil {
			hasMic = cur.HasMicrophone
		}
		if err := validateVoiceEnable(cam.Name, cam.Enabled, hasMic); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// Алиас регистрируется ДО сохранения: если go2rtc его не принял,
		// включённая комната молчала бы, а оператор видел бы «включено».
		if h.streamAlias != nil {
			if err := h.streamAlias(r.Context(), cam.ID, cam.Name); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{
					"error": "не удалось зарегистрировать поток " + cam.Name + " в go2rtc: " + err.Error(),
				})
				return
			}
		}
	}

	s, err := h.repo.UpdateSettings(r.Context(), id, req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Применяем изменения к процессу транскодирования сразу, не дожидаясь
	// фонового цикла: пользователь ждёт звук после нажатия «Сохранить».
	if h.audio != nil {
		h.applyAudioState(id, s)
	}

	writeJSON(w, http.StatusOK, s)
}

// applyAudioState запускает или останавливает транскодирование звука
// в соответствии с настройками.
func (h *AudioHandler) applyAudioState(cameraID uuid.UUID, s *domain.AudioSettings) {
	if s.HasMicrophone && s.Enabled && s.Transcode {
		if !h.audio.IsTranscoding(cameraID) {
			// Источник — основной поток камеры: в нём уже есть звуковая дорожка.
			// Регистрацию пути-приёмника выполняет сам сервис аудио.
			if err := h.audio.StartTranscode(cameraID, cameraID.String(), ""); err != nil {
				log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).
					Msg("не удалось запустить звук камеры")
			}
		}
		return
	}
	if h.audio.IsTranscoding(cameraID) {
		h.audio.StopTranscode(cameraID)
	}
}

// Status возвращает состояние звука камеры: есть ли дорожка, какой кодек,
// идёт ли транскодирование.
// GET /api/v1/cameras/{id}/audio/status
func (h *AudioHandler) Status(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	st := domain.AudioStatus{
		CameraID:    id,
		AudioPath:   service.AudioStreamName(id),
		Transcoding: h.audio != nil && h.audio.IsTranscoding(id),
		Talking:     h.audio != nil && h.audio.IsTalking(id),
	}

	// Кодек определяем по RTSP-источнику. Это отдельный вызов ffprobe,
	// поэтому выполняется только по явному запросу из интерфейса.
	// Ответ кешируем ненадолго: кодек камеры не меняется на лету.
	var rtspURL string
	if h.cameraURL != nil {
		rtspURL = h.cameraURL(id)
	}
	if rtspURL != "" {
		if codec := service.DetectCodec(rtspURL); codec != "" {
			st.Available = true
			st.Codec = codec
			st.Transcoding = st.Transcoding || !service.NeedsTranscode(codec)
		}
		// Возможность обратного канала проверяем ВСЕГДА, когда известен адрес
		// камеры, а не только при найденном звуке в нашу сторону: бывают камеры
		// (например, .106 в текущем парке), которые отдают только обратный
		// канал — микрофона у них нет, а динамик есть. Прежняя проверка внутри
		// `if st.Available` такие камеры пропускала, и кнопка двусторонней связи
		// на них не появлялась.
		if direct := h.directURL(id); direct != "" {
			st.Backchannel = service.SupportsBackchannel(direct)
		}
	}
	// Звук в HLS есть, когда дорожка существует и приведена к AAC.
	st.AudioAvailable = st.Available

	writeJSON(w, http.StatusOK, st)
}

// StartTalk начинает передачу звука оператора на динамик камеры.
// POST /api/v1/cameras/{id}/audio/talk/start
func (h *AudioHandler) StartTalk(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if h.audio == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "audio service unavailable"})
		return
	}

	var req struct {
		SampleRate int    `json:"sample_rate"`
		Codec      string `json:"codec"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Проверяем возможность обратного канала заранее: без него ffmpeg
	// запустится, но камера не примет поток, и оператор будет говорить
	// в пустоту, ничего не подозревая.
	if direct := h.directURL(id); direct != "" && !service.SupportsBackchannel(direct) {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "камера не поддерживает приём звука (нет обратного аудиоканала)",
		})
		return
	}

	if _, err := h.audio.StartTalk(id, req.SampleRate, req.Codec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"talking": true})
}

// TalkChunk принимает порцию звука оператора (PCM s16le) и отправляет её
// на камеру. Тело запроса — сырые байты сэмплов.
// POST /api/v1/cameras/{id}/audio/talk/chunk
func (h *AudioHandler) TalkChunk(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if h.audio == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "audio service unavailable"})
		return
	}

	// Ограничиваем размер порции: клиент шлёт фрагменты по ~100 мс,
	// всё, что сильно больше, — это ошибка или злоупотребление.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(body) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty audio chunk"})
		return
	}

	if err := h.audio.WriteTalk(id, body); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// StopTalk завершает передачу звука на камеру.
// POST /api/v1/cameras/{id}/audio/talk/stop
func (h *AudioHandler) StopTalk(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}
	if h.audio != nil {
		h.audio.StopTalk(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"talking": false})
}

// ListEvents возвращает события аудиодетекции.
// GET /api/v1/audio/events?camera_id=&class=&page=&page_size=
func (h *AudioHandler) ListEvents(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	var cameraID *uuid.UUID
	if raw := r.URL.Query().Get("camera_id"); raw != "" {
		if id, err := uuid.Parse(raw); err == nil {
			cameraID = &id
		}
	}

	events, total, err := h.repo.ListEvents(r.Context(), cameraID,
		strings.TrimSpace(r.URL.Query().Get("class")), page, pageSize)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"events":    events,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

// Classes возвращает список классов звуков для интерфейса.
// GET /api/v1/audio/classes
func (h *AudioHandler) Classes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"classes": domain.AudioClasses})
}

// Stats возвращает сводку по звуку.
// GET /api/v1/audio/stats
func (h *AudioHandler) Stats(w http.ResponseWriter, r *http.Request) {
	camerasWithAudio, events24h, err := h.repo.Stats(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	transcoding := 0
	if h.audio != nil {
		transcoding = len(h.audio.ActiveCameras())
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cameras_with_audio": camerasWithAudio,
		"transcoding":        transcoding,
		"events_24h":         events24h,
	})
}

// validateAudioSettings проверяет корректность настроек звука.
func validateAudioSettings(req *domain.UpdateAudioSettingsRequest) error {
	if req.Volume != nil && (*req.Volume < 0 || *req.Volume > 1) {
		return errStr("volume must be between 0 and 1")
	}
	if req.AudioThreshold != nil && (*req.AudioThreshold < 0 || *req.AudioThreshold > 1) {
		return errStr("audio_threshold must be between 0 and 1")
	}
	if req.SourceCodec != nil {
		switch *req.SourceCodec {
		case "auto", "g711", "opus", "aac":
		default:
			return errStr("source_codec must be one of: auto, g711, opus, aac")
		}
	}
	if req.SpeakerCodec != nil {
		switch *req.SpeakerCodec {
		case "g711", "aac":
		default:
			return errStr("speaker_codec must be one of: g711, aac")
		}
	}
	if req.AudioEvents != nil {
		known := make(map[string]bool, len(domain.AudioClasses))
		for _, c := range domain.AudioClasses {
			known[c.Value] = true
		}
		for _, e := range req.AudioEvents {
			if !known[e] {
				return errStr("unknown audio event class: " + e)
			}
		}
	}
	return nil
}

// voiceSettingSpec описывает допустимое переопределение комнаты голосового
// шлюза: тип, границы и закрытый список значений. Список ЗАКРЫТ, потому что
// шлюз молча игнорирует незнакомые ключи: опечатка без отказа выглядела бы
// как «настроено, но почему-то не действует».
type voiceSettingSpec struct {
	kind    string // "string" | "bool" | "number"
	min     float64
	max     float64
	choices []string
	// nonEmpty требуем содержимое: пустая wake-модель означала бы «тихо
	// вернуться к акустической голове», хотя галочка говорит «включено».
	nonEmpty bool
}

var voiceSettingSpecs = map[string]voiceSettingSpec{
	"wake_word":        {kind: "string", nonEmpty: true},
	"wake_vosk_model":  {kind: "string", nonEmpty: true},
	"wake_threshold":   {kind: "number", min: 0, max: 1},
	"wake_highpass_hz": {kind: "number", min: 0, max: 1000},
	"pause_endpoint":   {kind: "bool"},
	"streaming_stt":    {kind: "bool"},
	"webrtc":           {kind: "bool"},
	"attention_pip":    {kind: "bool"},
	"followup":         {kind: "string", choices: []string{"none", "question", "all"}},
}

// validateVoiceGatewaySettings проверяет переопределения комнаты.
// nil/пустой объект допустим: это «всё по умолчанию шлюза».
func validateVoiceGatewaySettings(settings map[string]any) error {
	for key, value := range settings {
		spec, ok := voiceSettingSpecs[key]
		if !ok {
			return errStr("unknown voice setting: " + key)
		}
		switch spec.kind {
		case "string":
			s, ok := value.(string)
			if !ok {
				return errStr("voice setting " + key + " must be a string")
			}
			if spec.nonEmpty && strings.TrimSpace(s) == "" {
				return errStr("voice setting " + key + " must not be empty")
			}
			if len(spec.choices) > 0 {
				found := false
				for _, c := range spec.choices {
					if s == c {
						found = true
					}
				}
				if !found {
					return errStr("voice setting " + key + " must be one of: " + strings.Join(spec.choices, ", "))
				}
			}
		case "bool":
			if _, ok := value.(bool); !ok {
				return errStr("voice setting " + key + " must be true or false")
			}
		case "number":
			// JSON-декодер даёт float64; int принимаем на случай вызова из кода.
			var n float64
			switch v := value.(type) {
			case float64:
				n = v
			case int:
				n = float64(v)
			default:
				return errStr("voice setting " + key + " must be a number")
			}
			if n < spec.min || n > spec.max {
				return errStr("voice setting " + key + " is out of range")
			}
		}
	}
	return nil
}

// voiceRoomNameRe: имя камеры становится именем комнаты шлюза, из него
// строятся env-подобные ключи (верхний регистр, дефис сохраняется) и запись
// в таблицу Area роутера. Латиница, цифры и дефис — как у живых имён.
var voiceRoomNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// validateVoiceEnable проверяет, можно ли подключить камеру к шлюзу.
func validateVoiceEnable(name string, cameraEnabled, hasMic bool) error {
	if !cameraEnabled {
		return errStr("камера выключена: включите её, чтобы подключить голосовой шлюз")
	}
	if !voiceRoomNameRe.MatchString(name) {
		return errStr("имя камеры должно быть латиницей в нижнем регистре: строчные буквы, цифры и дефис")
	}
	if !hasMic {
		return errStr("у камеры нет микрофона: голосовому шлюзу нечего слушать")
	}
	return nil
}
