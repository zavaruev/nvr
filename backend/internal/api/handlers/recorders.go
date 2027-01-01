package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/dvr"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

// RecorderHandler — видеорегистраторы: карточка устройства, его каналы и
// подключение каналов к серверу камерами.
//
// Отдельный обработчик от камер: регистратор — другое устройство со своими
// вопросами (какие каналы живы, есть ли диск, сколько на нём места), и
// смешивать их в одном файле значило бы получить обработчик, где половина
// методов решает чужие задачи.
type RecorderHandler struct {
	svc *service.DVRService
	// guard опознаёт пользователя по токену из ссылки: поток архива играет
	// тег <video>, а он не умеет передавать заголовок Authorization.
	guard *AccessGuard
}

func NewRecorderHandler(svc *service.DVRService) *RecorderHandler {
	return &RecorderHandler{svc: svc}
}

// WithGuard подключает проверку токена из ссылки — она нужна потоку архива.
func (h *RecorderHandler) WithGuard(g *AccessGuard) *RecorderHandler {
	h.guard = g
	return h
}

// List отдаёт все регистраторы с каналами и дисками.
func (h *RecorderHandler) List(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if list == nil {
		list = []domain.Recorder{}
	}
	writeJSON(w, http.StatusOK, list)
}

// Get отдаёт один регистратор.
func (h *RecorderHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	rec, err := h.svc.Get(r.Context(), id)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// Create заводит регистратор.
//
// Ответ — уже опрошенное устройство: каналы, диск и часы заполняются сразу,
// чтобы оператор не гадал, верны ли логин и пароль.
func (h *RecorderHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateRecorderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверное тело запроса"})
		return
	}
	if err := validate.Struct(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужно имя и адрес регистратора"})
		return
	}
	rec, err := h.svc.Create(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

// Update меняет карточку регистратора.
func (h *RecorderHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	var req domain.UpdateRecorderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверное тело запроса"})
		return
	}
	rec, err := h.svc.Update(r.Context(), id, req)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// Delete убирает регистратор из списка.
func (h *RecorderHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	if err := h.svc.Delete(r.Context(), id); err != nil {
		if errors.Is(err, postgres.ErrRecorderNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Refresh опрашивает регистратор немедленно.
//
// Ждёт ответа устройства и отдаёт свежую карточку: оператор нажал
// «Обновить» именно для того, чтобы увидеть результат сейчас.
func (h *RecorderHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	rec, err := h.svc.Refresh(r.Context(), id)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// AttachChannel заводит камеру сервера по каналу регистратора.
func (h *RecorderHandler) AttachChannel(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	channel, err := strconv.Atoi(chi.URLParam(r, "channel"))
	if err != nil || channel < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный номер канала"})
		return
	}
	cam, err := h.svc.AttachChannel(r.Context(), id, channel)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, cam)
}

// DetachChannel отвязывает канал от камеры (камера остаётся).
func (h *RecorderHandler) DetachChannel(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	channel, err := strconv.Atoi(chi.URLParam(r, "channel"))
	if err != nil || channel < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный номер канала"})
		return
	}
	if err := h.svc.DetachChannel(r.Context(), id, channel); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RecorderTimelineItem — запись из архива регистратора для шкалы времени.
//
// Поля те же, что у обычной записи сервера: так страница архива рисует
// дорожку одинаково, независимо от того, откуда взялись записи.
type RecorderTimelineItem struct {
	ID        string `json:"id"`
	Recorder  string `json:"recorder_id"`
	Channel   int    `json:"channel"`
	File      string `json:"file"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	SizeBytes int64  `json:"size_bytes"`
}

// RecorderTimeline — записи канала из архива регистратора за сутки.
//
// Отдельный маршрут, а не параметр у /recordings/timeline: у регистратора
// записи лежат на его диске и ищутся его протоколом, а не в нашей базе.
// Живой запрос к устройству: список зависит от того, что сейчас на диске.
func (h *RecorderHandler) RecorderTimeline(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	channel, err := strconv.Atoi(chi.URLParam(r, "channel"))
	if err != nil || channel < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный номер канала"})
		return
	}
	dateStr := r.URL.Query().Get("date")
	if dateStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужна дата"})
		return
	}
	day, err := time.ParseInLocation("2006-01-02", dateStr, time.Local)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверная дата"})
		return
	}

	rec, err := h.svc.Get(r.Context(), id)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	files, err := h.svc.Files(r.Context(), rec, channel, day, day.AddDate(0, 0, 1))
	if err != nil {
		// Устройство недоступно или не отдало список — это не 500: оператору
		// нужно понять, что архив регистратора сейчас посмотреть нельзя.
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "не удалось прочитать архив регистратора: " + err.Error(),
		})
		return
	}

	items := make([]RecorderTimelineItem, 0, len(files))
	// Воспроизводима ли запись: устройство должно отдавать адрес потока.
	// У Hikvision он есть, у XM (DVRIP) — пока нет.
	playable := false
	for _, f := range files {
		if f.URI != "" {
			playable = true
		}
		items = append(items, RecorderTimelineItem{
			ID:        fmt.Sprintf("dvr:%s:%s", rec.ID, f.Name),
			Recorder:  rec.ID.String(),
			Channel:   f.Channel,
			File:      f.Name,
			StartTime: f.Start.Format(time.RFC3339),
			EndTime:   f.End.Format(time.RFC3339),
			SizeBytes: f.Size,
		})
	}

	// Пояснение для интерфейса: почему записей нет. Диск — самая частая
	// причина, и по одному пустому списку это не понять.
	note := ""
	if len(rec.Disks) == 0 {
		note = "в регистраторе не найден диск"
	} else if len(items) == 0 {
		note = "за этот день записей нет"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"date":    dateStr,
		"channel": channel,
		"items":   items,
		"note":    note,
		// Воспроизводима ли запись: у Hikvision устройство отдаёт адрес
		// потока, у XM (DVRIP) — пока нет.
		"playback": playable,
	})
}

// Stream отдаёт поток записи из архива регистратора.
//
// Маршрут вне JWT-группы: поток играет тег <video>, который не умеет
// передавать заголовок Authorization, поэтому токен идёт в query и
// пользователя опознаёт guard.
//
// Как работает. Сервер находит запись в архиве устройства по времени, берёт
// адрес воспроизведения, который отдал сам регистратор, и читает его через
// ffmpeg: видео копируется как есть, звук перекодируется в AAC (G.711 в mp4
// не кладётся), результат уходит клиенту MP4-потоком. Ничего не сохраняется
// на диск — оператор просто смотрит запись.
func (h *RecorderHandler) Stream(w http.ResponseWriter, r *http.Request) {
	if h.guard == nil || h.guard.User(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "требуется авторизация"})
		return
	}
	if !h.guard.User(r).HasPermission(domain.PermRecordersManage) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "нет права на просмотр архива регистратора"})
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный идентификатор"})
		return
	}
	channel, err := strconv.Atoi(chi.URLParam(r, "channel"))
	if err != nil || channel < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный номер канала"})
		return
	}
	start, err := time.Parse(time.RFC3339, r.URL.Query().Get("start"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужна дата начала записи"})
		return
	}
	end, err := time.Parse(time.RFC3339, r.URL.Query().Get("end"))
	if err != nil || !end.After(start) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "нужна дата конца записи"})
		return
	}

	ctx := r.Context()
	rec, err := h.svc.Get(ctx, id)
	if errors.Is(err, postgres.ErrRecorderNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "регистратор не найден"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Ищем записи за сутки, в которые попадает запрошенное время: начало
	// просмотра может быть как началом записи, так и её серединой —
	// перемотка внутри записи приходит сюда тем же запросом.
	dayStart := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, start.Location())
	files, err := h.svc.Files(ctx, rec, channel, dayStart, dayStart.Add(24*time.Hour))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "не удалось прочитать архив регистратора: " + err.Error(),
		})
		return
	}
	var (
		uri       string
		fileStart time.Time
	)
	for _, f := range files {
		if f.URI == "" {
			continue
		}
		// Запись, внутрь которой попадает начало просмотра.
		if !start.After(f.End) && !end.Before(f.Start) {
			uri, fileStart = f.URI, f.Start
			break
		}
	}
	if uri == "" {
		// Запись не нашлась — либо её уже нет на диске, либо устройство не
		// отдаёт адрес воспроизведения (у XM такого поля нет вовсе).
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "у регистратора нет адреса воспроизведения для этой записи",
		})
		return
	}

	// Начало просмотра внутри записи: в адрес устройства подставляем нужное
	// время, иначе поток пойдёт с начала записи.
	if start.After(fileStart.Add(2*time.Second)) {
		uri = dvr.ShiftPlaybackStart(uri, start)
	}
	// Hikvision отдаёт в ссылке порт веб-службы вместо RTSP — без правки
	// поток не открывается.
	uri = dvr.FixRTSPPort(uri, rec.Port)
	streamURL, err := dvr.WithCredentials(uri, rec.Username, rec.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Сколько читать: длительность записи плюс небольшой запас. Предел в
	// четыре часа — чтобы случайно не занять ffmpeg на сутки, если пришло
	// окно «за весь день».
	seconds := int(end.Sub(start).Seconds()) + 2
	if seconds <= 0 {
		seconds = 60
	}
	if seconds > 4*3600 {
		seconds = 4 * 3600
	}

	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-rtsp_transport", "tcp",
		"-i", streamURL,
		"-t", strconv.Itoa(seconds),
		// Видео не перекодируем: запись уже готова, а перекодирование
		// съело бы процессор без пользы. Звук — да: G.711 в mp4 не кладётся.
		"-c:v", "copy",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "mp4", "-movflags", "frag_keyframe+empty_moov",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := cmd.Start(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "ffmpeg недоступен: " + err.Error(),
		})
		return
	}
	// Оператор закрыл плеер или перемотал запись — ffmpeg больше не нужен.
	// Отмена контекста запроса приходит не всегда: соединение может
	// закрыться в тот момент, когда мы ещё не писали в него, и тогда процесс
	// остался бы висеть, держа поток с регистратора.
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// Первый кусок читаем до заголовков ответа: если устройство не отдало
	// поток, честнее ответить ошибкой, чем начать отдавать пустое видео.
	first := make([]byte, 32*1024)
	n, readErr := stdout.Read(first)
	if n == 0 {
		log.Warn().Err(readErr).Str("регистратор", rec.Name).
			Str("канал", strconv.Itoa(channel)).
			Msg("архив регистратора: поток не открылся")
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "регистратор не отдал запись: " + stderr.String(),
		})
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	if _, err := w.Write(first[:n]); err != nil {
		return
	}
	// Дальше — до конца записи или пока оператор не закроет плеер.
	// Процесс добьёт defer выше.
	_, _ = io.Copy(w, stdout)
}
