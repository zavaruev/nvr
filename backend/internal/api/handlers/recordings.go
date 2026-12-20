package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/jwtauth/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
	miniorepo "github.com/nvr/backend/internal/repository/minio"
	"github.com/nvr/backend/internal/service"
	"github.com/rs/zerolog/log"
)

type RecordingHandler struct {
	db *pgxpool.Pool
	// videoRepo может быть nil, если MinIO недоступен: тогда архив
	// остаётся доступен для чтения метаданных, но без ссылок на файлы.
	videoRepo *miniorepo.VideoRepo
	// storage нужен для отдачи файлов из локального хранилища.
	storage *service.StorageService
	// guard — что видно тому, кто пришёл: архив фильтруется по доступу к
	// камере так же, как список камер.
	guard *AccessGuard
}

func NewRecordingHandler(db *pgxpool.Pool, videoRepo *miniorepo.VideoRepo, storage *service.StorageService) *RecordingHandler {
	return &RecordingHandler{db: db, videoRepo: videoRepo, storage: storage}
}

// WithGuard подключает проверку доступа к камерам.
func (h *RecordingHandler) WithGuard(guard *AccessGuard) *RecordingHandler {
	h.guard = guard
	return h
}

// signedURL возвращает ссылку на файл записи.
// Пустая строка означает, что ссылку получить не удалось.
//
// Ссылка ВСЕГДА относительная (на этот же хост, что и интерфейс), потому что
// presigned-ссылка MinIO подписана под конкретный Host и ломается при открытии
// архива с другого компьютера или через внешний IP. Бэкенд сам выступит прокси:
// объект из MinIO отдаёт обработчик File.
func (h *RecordingHandler) signedURL(filePath string) string {
	if filePath == "" {
		return ""
	}
	return "/api/v1/recordings/file?path=" + url.QueryEscape(filePath)
}

// clipTokenAllowsPath проверяет, что ссылка на запись выдана именно для path.
//
// Токен клипа подписан тем же ключом, что и сессия, поэтому без этой привязки
// он открывал бы любой файл, доступный аккаунту. Обычный токен сессии (без
// отметки clip_path) здесь не ограничивается: его проверяет guard по доступу
// к камере записи, как и раньше.
func clipTokenAllowsPath(tokenAuth *jwtauth.JWTAuth, tokenStr, path string) bool {
	if tokenAuth == nil || tokenStr == "" {
		return true
	}
	tok, err := jwtauth.VerifyToken(tokenAuth, tokenStr)
	if err != nil || tok == nil {
		return true
	}
	raw, ok := tok.Get("clip_path")
	if !ok {
		return true
	}
	want, _ := raw.(string)
	return want == path
}

// File отдаёт файл записи — из MinIO или с локального диска.
// GET /api/v1/recordings/file?path=minio%3A... | local%3A%2F...
//
// Зарегистрирован вне JWT-группы: файл воспроизводится в теге <video>,
// который не передаёт заголовок Authorization. Токен проверяется в query.
//
// Отдача идёт через бэкенд (а не presigned-ссылкой MinIO), потому что подпись
// MinIO привязана к Host: при открытии интерфейса по внешнему адресу
// такая ссылка указывала бы на localhost клиента и не работала.
func (h *RecordingHandler) File(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}

	// Ссылка на клип подписана под конкретную запись: токен, пришедший с
	// другим путём, не должен открывать чужой файл, даже если у аккаунта
	// есть к нему доступ.
	var tokenAuth *jwtauth.JWTAuth
	if h.guard != nil {
		tokenAuth = h.guard.tokenAuth
	}
	tokenStr := r.URL.Query().Get("jwt")
	if tokenStr == "" {
		tokenStr = r.URL.Query().Get("token")
	}
	if !clipTokenAllowsPath(tokenAuth, tokenStr, path) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "ссылка выдана на другую запись"})
		return
	}

	// Скачивание отдаём с именем файла: браузер иначе сохранит объект
	// как «file» без расширения, и открыть его будет нечем.
	if r.URL.Query().Get("download") != "" {
		name := recordingFileName(r.URL.Query().Get("name"))
		w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	}

	// Маршрут зарегистрирован вне JWT-группы (файл воспроизводится в теге
	// <video>, а он не умеет передавать заголовок Authorization), но
	// проверка токена раньше жила только в комментарии: файл архива
	// отдавался без авторизации вообще. Теперь пользователя опознаёт
	// guard — по токену из запроса, а не по заголовку.
	if h.guard.User(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "требуется авторизация"})
		return
	}

	// Доступ проверяем по камере записи, а не по факту знания пути: иначе
	// скачанная один раз ссылка открывала бы чужие камеры.
	var fileCameraID *uuid.UUID
	if err := h.db.QueryRow(r.Context(),
		`SELECT camera_id FROM recordings WHERE file_path = $1 LIMIT 1`, path).Scan(&fileCameraID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}
	if fileCameraID == nil || !h.guard.Allows(r, *fileCameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")

	if strings.HasPrefix(path, "local:") {
		full, err := service.LocalRecordingPath(path)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
			return
		}
		// ServeFile сам разбирается с Range-запросами и отдаёт 206.
		http.ServeFile(w, r, full)
		return
	}

	if h.videoRepo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "storage unavailable"})
		return
	}

	key := strings.TrimPrefix(path, "minio:")
	offset, length, err := parseRange(r.Header.Get("Range"))
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", length))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	obj, err := h.videoRepo.OpenRange(r.Context(), key, offset)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}
	defer obj.Close()

	size := obj.Size
	if length > 0 && offset+length > size {
		length = size - offset
	}
	if length <= 0 {
		length = size - offset
	}

	if offset > 0 || length < size {
		// Частичный ответ: без него Chrome не начинает воспроизведение
		// и не даёт перематывать.
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	// Стримим без буферизации в память: клипы бывают по 20+ МБ.
	io.CopyN(w, obj, length)
}

// maxClipSeconds — предел длительности вырезаемого фрагмента.
//
// Вырезка идёт с ПЕРЕКОДИРОВАНИЕМ (см. ниже), и десять минут 1080p — это
// минуты работы процессора. Фрагмент в архиве нужен, чтобы показать эпизод,
// а не запись целиком: для целой записи есть скачивание файла.
const maxClipSeconds = 600

// Clip вырезает фрагмент записи между двумя кадрами и отдаёт его файлом.
// GET /api/v1/recordings/clip?path=local%3A...&from=12.480&to=18.320&name=...
//
// Почему перекодирование, а не «-c copy». Копирование потока режет по
// ключевым кадрам: у камеры с GOP в две секунды «фрагмент с 12.48» начинался
// бы с 12.0 или 14.0, а конец уезжал бы на столько же. Оператору нужен ровно
// тот кадр, который он отметил, поэтому поток декодируется и кодируется
// заново — зато границы точные до кадра.
//
// Точность при этом не теряется от быстрой перемотки: ffmpeg запускается с
// -ss на полторы секунды РАНЬШЕ начала (это дешёвый переход к ближайшему
// ключевому кадру), а затем отбрасывает лишнее вторым -ss уже после входа.
func (h *RecordingHandler) Clip(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	if path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	from, errFrom := strconv.ParseFloat(q.Get("from"), 64)
	to, errTo := strconv.ParseFloat(q.Get("to"), 64)
	if errFrom != nil || errTo != nil || from < 0 || to <= from {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные границы фрагмента"})
		return
	}
	if to-from > maxClipSeconds {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("фрагмент длиннее %d с — скачайте запись целиком", maxClipSeconds)})
		return
	}
	// Границы приходят в секундах с долями: кадр — это 1/25 или 1/30 секунды,
	// и округлять до целых секунд означало бы терять как раз ту точность,
	// ради которой всё делается.
	if h.guard.User(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "требуется авторизация"})
		return
	}

	var fileCameraID *uuid.UUID
	if err := h.db.QueryRow(r.Context(),
		`SELECT camera_id FROM recordings WHERE file_path = $1 LIMIT 1`, path).Scan(&fileCameraID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}
	if fileCameraID == nil || !h.guard.Allows(r, *fileCameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}

	if !strings.HasPrefix(path, "local:") {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "вырезка фрагмента из хранилища MinIO пока не поддерживается"})
		return
	}
	full, err := service.LocalRecordingPath(path)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
		return
	}
	if _, err := os.Stat(full); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording file not found"})
		return
	}

	tmp, err := os.CreateTemp("", "nvr-clip-*.mp4")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось создать временный файл"})
		return
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)

	// Полторы секунды запаса до начала: столько ffmpeg декодирует, чтобы
	// точно встать на нужный кадр, а лишнее отбрасывается вторым -ss.
	const preroll = 1.5
	start := from
	seek := 0.0
	if start > preroll {
		seek = start - preroll
	}
	dur := to - from

	// Общий предел на всю операцию: страховка от зависшего ffmpeg.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-ss", fmt.Sprintf("%.3f", seek),
		"-i", full,
		"-ss", fmt.Sprintf("%.3f", start-seek),
		"-t", fmt.Sprintf("%.3f", dur),
		"-map", "0:v:0", "-map", "0:a:0?",
		// libx264 veryfast — компромисс: вырезка секундного фрагмента
		// занимает меньше секунды, а качество не хуже исходного при crf 20.
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "20",
		"-c:a", "aac", "-b:a", "96k",
		"-movflags", "+faststart",
		"-y", tmpName,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		log.Error().Err(err).Str("stderr", stderr.String()).Msg("вырезка фрагмента не удалась")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ffmpeg не смог вырезать фрагмент"})
		return
	}

	info, err := os.Stat(tmpName)
	if err != nil || info.Size() == 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "пустой фрагмент"})
		return
	}

	name := recordingFileName(q.Get("name"))
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	// ServeFile отдаст файл целиком и не даст браузеру кешировать его как
	// статику: имя временного файла одноразовое.
	http.ServeFile(w, r, tmpName)
}

// recordingFileName готовит безопасное имя файла для скачивания.
//
// Имя приходит из интерфейса (камера + время), поэтому в нём нельзя
// доверять ничему: кавычки и перевод строки сломали бы заголовок
// Content-Disposition, а разделители пути — позволили бы записать
// файл вне папки загрузок.
func recordingFileName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "recording.mp4"
	}

	// Оставляем буквы, цифры и безопасную пунктуацию. Кириллицу сохраняем:
	// имена камер у нас русские, и вырезать их было бы неудобно.
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'а' && r <= 'я', r >= 'А' && r <= 'Я', r == 'ё', r == 'Ё':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		}
	}

	name := strings.TrimSpace(b.String())
	if name == "" {
		return "recording.mp4"
	}
	if !strings.HasSuffix(strings.ToLower(name), ".mp4") {
		name += ".mp4"
	}
	return name
}

// parseRange разбирает заголовок Range вида "bytes=0-1023".
// Возвращает смещение и длину. Если заголовка нет — offset=0, length=0
// (это означает «отдать файл целиком»).
func parseRange(header string) (offset, length int64, err error) {
	if header == "" {
		return 0, 0, nil
	}
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok {
		return 0, 0, nil // неизвестный формат — отдаём файл целиком
	}
	spec = strings.TrimSpace(strings.Split(spec, ",")[0])
	startStr, endStr, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, fmt.Errorf("invalid range")
	}

	if startStr == "" {
		// Форма "bytes=-500": последние 500 байт — для видео не нужна,
		// отдаём файл целиком.
		return 0, 0, nil
	}
	offset, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil || offset < 0 {
		return 0, 0, fmt.Errorf("invalid range start")
	}
	if endStr == "" {
		return offset, 0, nil // "bytes=500-" — до конца файла
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < offset {
		return 0, 0, fmt.Errorf("invalid range end")
	}
	return offset, end - offset + 1, nil
}

func (h *RecordingHandler) List(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	cameraIDStr := r.URL.Query().Get("camera_id")
	var cameraID *uuid.UUID
	if cameraIDStr != "" {
		id, err := uuid.Parse(cameraIDStr)
		if err == nil {
			cameraID = &id
		}
	}

	// resolution и codec могут быть NULL — приводим к пустой строке,
	// иначе rows.Scan не сможет записать NULL в string и запись молча теряется.
	// JOIN с cameras нужен, чтобы в архиве показывать имя камеры, а не UUID.
	query := `SELECT r.id, r.camera_id, COALESCE(c.name,'') AS camera_name,
		r.start_time, r.end_time,
		EXTRACT(EPOCH FROM (r.end_time - r.start_time))::float as duration,
		r.file_path, r.file_size, COALESCE(r.resolution,'') AS resolution,
		COALESCE(r.codec,'') AS codec, r.event_triggered, COALESCE(r.metadata,'{}') AS metadata,
		COALESCE(r.trigger_type,'') AS trigger_type, COALESCE(r.trigger_detail,'') AS trigger_detail,
		COALESCE(r.triggers, '[]') AS triggers, r.protected
		FROM recordings r LEFT JOIN cameras c ON c.id = r.camera_id WHERE 1=1`
	countQuery := `SELECT COUNT(*) FROM recordings WHERE 1=1`
	args := []interface{}{}
	argIdx := 1

	if cameraID != nil {
		query += ` AND camera_id = $` + strconv.Itoa(argIdx)
		countQuery += ` AND camera_id = $` + strconv.Itoa(argIdx)
		args = append(args, cameraID.String())
		argIdx++
	}

	// Фильтр по причине записи — основной способ найти нужное в архиве:
	// «покажи всё, что записалось из-за номеров».
	if trigger := r.URL.Query().Get("trigger"); trigger != "" {
		query += ` AND r.trigger_type = $` + strconv.Itoa(argIdx)
		countQuery += ` AND trigger_type = $` + strconv.Itoa(argIdx)
		args = append(args, trigger)
		argIdx++
	}

	// Фильтр по доступу: nil (доступ ко всему парку) означает «без
	// ограничений», пустой массив — «не видно ничего».
	if allowed := allowedCameraFilter(r, h.guard); allowed != nil {
		query += ` AND r.camera_id = ANY($` + strconv.Itoa(argIdx) + `::uuid[])`
		countQuery += ` AND camera_id = ANY($` + strconv.Itoa(argIdx) + `::uuid[])`
		args = append(args, allowed)
		argIdx++
	}

	// Поиск по расшифровке триггера: номер машины, имя человека, класс объекта.
	if search := strings.TrimSpace(r.URL.Query().Get("search")); search != "" {
		cond := ` AND r.trigger_detail ILIKE $` + strconv.Itoa(argIdx)
		query += cond
		countQuery += ` AND trigger_detail ILIKE $` + strconv.Itoa(argIdx)
		args = append(args, "%"+search+"%")
		argIdx++
	}

	// Период: таймлайн показывает сутки целиком, а не первую страницу архива.
	// Границы сравниваются с началом записи и сдвинуты вправо: запись,
	// начавшаяся в 23:59:59 и закончившаяся после полуночи, принадлежит тому
	// дню, в котором началась.
	for _, bound := range []struct {
		key  string
		sign string
	}{
		{"from", ">="},
		{"to", "<"},
	} {
		raw := strings.TrimSpace(r.URL.Query().Get(bound.key))
		if raw == "" {
			continue
		}
		at, ok := parseTimeBound(raw)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "from и to — это дата или время в формате RFC3339"})
			return
		}
		query += ` AND r.start_time ` + bound.sign + ` $` + strconv.Itoa(argIdx)
		countQuery += ` AND start_time ` + bound.sign + ` $` + strconv.Itoa(argIdx)
		args = append(args, at)
		argIdx++
	}

	// Total count
	var total int64
	if err := h.db.QueryRow(r.Context(), countQuery, args...).Scan(&total); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	offset := (page - 1) * pageSize
	query += ` ORDER BY r.start_time DESC LIMIT $` + strconv.Itoa(argIdx) + ` OFFSET $` + strconv.Itoa(argIdx+1)
	args = append(args, pageSize, offset)

	rows, err := h.db.Query(r.Context(), query, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	recordings := make([]domain.Recording, 0)
	// Ссылки на файлы формируем отдельно: они не входят в domain.Recording,
	// но нужны фронтенду для воспроизведения.
	urls := make([]string, 0, 20)
	for rows.Next() {
		var rec domain.Recording
		var triggers []byte
		if err := rows.Scan(
			&rec.ID, &rec.CameraID, &rec.CameraName, &rec.StartTime, &rec.EndTime,
			&rec.Duration, &rec.FilePath, &rec.FileSize,
			&rec.Resolution, &rec.Codec, &rec.EventTriggered, &rec.Metadata,
			&rec.TriggerType, &rec.TriggerDetail, &triggers, &rec.Protected,
		); err != nil {
			continue
		}
		if len(triggers) > 0 {
			json.Unmarshal(triggers, &rec.Triggers)
		}
		recordings = append(recordings, rec)
		urls = append(urls, h.signedURL(rec.FilePath))
	}

	// Подписи ссылок генерируются параллельно, поэтому собираем ответ вручную.
	items := make([]map[string]any, 0, len(recordings))
	for i, rec := range recordings {
		items = append(items, recordingResponse(rec, urls[i]))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"recordings": items,
		"total":      total,
		"page":       page,
		"page_size":  pageSize,
	})
}

// parseTimeBound разбирает границу периода в запросе архива.
//
// Принимаются два вида: полное время с часовым поясом (RFC3339) и просто
// дата. Телефон присылает полное время — сутки у него начинаются по часам
// устройства, а не сервера. Дата без времени остаётся удобной для браузера и
// для запросов руками: она толкуется в часовом поясе сервера, потому что
// другого пояса у него нет.
func parseTimeBound(raw string) (time.Time, bool) {
	if at, err := time.Parse(time.RFC3339, raw); err == nil {
		return at, true
	}
	if at, err := time.ParseInLocation("2006-01-02", raw, time.Local); err == nil {
		return at, true
	}
	return time.Time{}, false
}

func (h *RecordingHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	var rec domain.Recording
	var triggersJSON []byte
	err = h.db.QueryRow(r.Context(),
		`SELECT r.id, r.camera_id, COALESCE(c.name,'') AS camera_name,
		r.start_time, r.end_time,
		EXTRACT(EPOCH FROM (r.end_time - r.start_time))::float as duration,
		r.file_path, r.file_size, COALESCE(r.resolution,'') AS resolution,
		COALESCE(r.codec,'') AS codec, r.event_triggered, COALESCE(r.metadata,'{}') AS metadata,
		COALESCE(r.trigger_type,'') AS trigger_type, COALESCE(r.trigger_detail,'') AS trigger_detail,
		COALESCE(r.triggers, '[]') AS triggers, r.protected
		FROM recordings r LEFT JOIN cameras c ON c.id = r.camera_id WHERE r.id = $1`, id.String(),
	).Scan(
		&rec.ID, &rec.CameraID, &rec.CameraName, &rec.StartTime, &rec.EndTime,
		&rec.Duration, &rec.FilePath, &rec.FileSize,
		&rec.Resolution, &rec.Codec, &rec.EventTriggered, &rec.Metadata,
		&rec.TriggerType, &rec.TriggerDetail, &triggersJSON, &rec.Protected,
	)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}

	// Запись скрытой камеры отвечает тем же «не найдено»: по разнице
	// ответов можно было бы перечислить парк.
	if !h.guard.Allows(r, rec.CameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}

	// Ссылка на файл в хранилище (действует час).
	writeJSON(w, http.StatusOK, recordingResponse(rec, h.signedURL(rec.FilePath)))
}

// recordingResponse добавляет к записи временную ссылку на файл.
func recordingResponse(rec domain.Recording, url string) map[string]any {
	return map[string]any{
		"id":              rec.ID,
		"camera_id":       rec.CameraID,
		"camera_name":     rec.CameraName,
		"start_time":      rec.StartTime,
		"end_time":        rec.EndTime,
		"duration":        rec.Duration,
		"file_path":       rec.FilePath,
		"file_size":       rec.FileSize,
		"resolution":      rec.Resolution,
		"codec":           rec.Codec,
		"event_triggered": rec.EventTriggered,
		"trigger_type":    rec.TriggerType,
		"trigger_detail":  rec.TriggerDetail,
		// Массив всех срабатываний: в ленте архива видно, что клип вызван,
		// например, и человеком, и номером.
		"triggers": rec.Triggers,
		"metadata": rec.Metadata,
		// Protected — запись защищена от удаления: интерфейс по этому
		// признаку прячет кнопку удаления, очистка её не трогает.
		"protected": rec.Protected,
		"url":       url,
	}
}

func (h *RecordingHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	// Сначала забираем ключ объекта, чтобы удалить и файл, и запись.
	// Признак защиты читаем здесь же: иначе пришлось бы делать второй
	// запрос ради одной колонки.
	var filePath string
	var cameraID uuid.UUID
	var protected bool
	err = h.db.QueryRow(r.Context(),
		`SELECT COALESCE(file_path, ''), camera_id, protected FROM recordings WHERE id = $1`, id.String(),
	).Scan(&filePath, &cameraID, &protected)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}

	// Удаление — действие с последствием, и проверка доступа здесь нужна
	// не меньше, чем в списке: иначе право на архив в одном разделе
	// позволяло бы стереть записи камер, которых пользователь не видит.
	if !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}

	// Защищённую запись не удаляем: интерфейс должен отличить запрет от
	// «уже нет», иначе покажет «удалено», ничего не удалив.
	if protected {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "recording is protected"})
		return
	}

	if _, err := h.db.Exec(r.Context(), `DELETE FROM recordings WHERE id = $1`, id.String()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Файл удаляем после записи: если хранилище недоступно, метаданные
	// уже удалены и «осиротевший» объект можно убрать отдельной задачей.
	if h.videoRepo != nil && filePath != "" {
		if err := h.videoRepo.Delete(r.Context(), filePath); err != nil {
			log.Warn().Err(err).Str("key", filePath).Msg("failed to delete recording file from storage")
		}
	}

	writeJSON(w, http.StatusNoContent, nil)
}

// SetProtected включает или снимает защиту записи от удаления.
//
// Тело запроса: {"protected": true|false}. Защищённую запись не трогает ни
// очистка по сроку хранения и по месту на диске, ни ручное удаление.
func (h *RecordingHandler) SetProtected(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return
	}

	// Указатель, а не bool: отсутствие поля в теле — ошибка запроса, а не
	// «снять защиту».
	var req struct {
		Protected *bool `json:"protected"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Protected == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "protected: true|false is required"})
		return
	}

	var cameraID uuid.UUID
	err = h.db.QueryRow(r.Context(),
		`SELECT camera_id FROM recordings WHERE id = $1`, id.String()).Scan(&cameraID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}
	if !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording not found"})
		return
	}

	if _, err := h.db.Exec(r.Context(),
		`UPDATE recordings SET protected = $2 WHERE id = $1`, id.String(), *req.Protected,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":        id,
		"protected": *req.Protected,
	})
}

// Используемый time для ответа stats
var _ = time.Now
