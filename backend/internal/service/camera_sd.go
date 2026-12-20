package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
)

// Работа с SD-картой самой камеры OpenIPC: что на карте, идёт ли запись и
// какие клипы лежат.
//
// Почему это на стороне сервера, а не в браузере напрямую к камере. Камера
// отдаёт файлы записи по своему HTTP-серверу с Basic-аутентификацией и
// поддержкой Range (проверено на 192.168.1.121: /mnt/mmcblk0p1/<день>/<час-мин>.mp4
// отвечает 206 Partial Content). Но браузер в таком запросе показал бы
// оператору системный диалог логина, а интерфейс NVR живёт на другом адресе.
// Поэтому сервер ходит к камере сам и пересказывает ответ браузеру, сохраняя
// Range: без него тег <video> не даст перематывать 20-минутный клип.

// sdHTTPClient — отдельный клиент для чтения файлов записи.
//
// Общий транспорт Majestic с таймаутом 8 секунд здесь не подходит: клип
// весит ~250 МБ, и чтение длится дольше. Таймаут «общий» оставлен общему
// клиенту, а здесь ограничивает только контекст запроса. Транспорт при этом
// тот же — лишние соединения к слабой камере ни к чему.
var sdHTTPClient = &http.Client{Transport: majesticTransport}

var (
	sdDayRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	sdClipRe = regexp.MustCompile(`^[A-Za-z0-9._-]+\.mp4$`)
)

// CameraSDStatus — состояние SD-карты камеры и настройки записи на неё.
type CameraSDStatus struct {
	// Supported — камера OpenIPC, её CGI-скрипты отвечают про карту.
	Supported bool `json:"supported"`
	Present   bool `json:"present"`
	Mounted   bool `json:"mounted"`
	// Mountpoint, FS, Health — как карта смонтирована и здорова ли она.
	// health пустой на старых прошивках: скрипт проверки появился позже.
	Mountpoint string `json:"mountpoint,omitempty"`
	FS         string `json:"fs,omitempty"`
	Health     string `json:"health,omitempty"`
	Model      string `json:"model,omitempty"`
	// Размеры в килобайтах — как их считает сама камера (по df).
	TotalKb int64 `json:"total_kb,omitempty"`
	UsedKb  int64 `json:"used_kb,omitempty"`
	AvailKb int64 `json:"avail_kb,omitempty"`
	// Запись в файлы — раздел records конфигурации Majestic.
	Recording bool   `json:"recording"`
	Path      string `json:"path,omitempty"`
	Filename  string `json:"filename,omitempty"`
	SplitMin  int    `json:"split_min,omitempty"`
	MaxUsage  int    `json:"max_usage,omitempty"`
	Mode      string `json:"mode,omitempty"`
	// Error — почему не удалось спросить камеру. Оператору нужен текст
	// причины, а не пустая карточка.
	Error string `json:"error,omitempty"`
}

// CameraSDDay — день, за который на карте есть записи.
type CameraSDDay struct {
	Name  string `json:"name"` // 2026-12-18
	Clips int    `json:"clips"`
	MTime int64  `json:"mtime,omitempty"`
}

// CameraSDClip — один файл записи.
type CameraSDClip struct {
	Name  string `json:"name"` // 14-30.mp4
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
}

// CameraSDRecordSettings — что менять в разделе records Majestic.
//
// Указатели, а не значения: интерфейс может прислать только переключатель
// записи, не трогая разбивку и лимит заполнения карты.
type CameraSDRecordSettings struct {
	Enabled  *bool   `json:"enabled,omitempty"`
	SplitMin *int    `json:"split_min,omitempty"`
	MaxUsage *int    `json:"max_usage,omitempty"`
	Mode     *string `json:"mode,omitempty"`
}

// CameraSDService — доступ к SD-карте камер OpenIPC.
type CameraSDService struct {
	repo *postgres.CameraRepo
	// prefix — кеш каталога записей на карте по id камеры.
	//
	// Браузер проигрывает клип кусками и шлёт десятки Range-запросов;
	// без кеша каждый из них заново читал бы конфигурацию камеры, а
	// слабая камера такого темпа не держит.
	prefix sync.Map
}

// sdPrefixTTL — сколько помнить каталог записей: путь меняется только
// вместе с настройками записи, а чтение конфигурации — лишний запрос к камере.
const sdPrefixTTL = 5 * time.Minute

// cachedPrefix — сохранённый каталог записей и срок его годности.
type cachedPrefix struct {
	path    string
	expires time.Time
}

func NewCameraSDService(repo *postgres.CameraRepo) *CameraSDService {
	return &CameraSDService{repo: repo}
}

// cameraFor берёт камеру и проверяет, что у неё есть IP и это OpenIPC.
func (s *CameraSDService) cameraFor(ctx context.Context, id uuid.UUID) (*domain.Camera, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(string(cam.Vendor), "openipc") {
		return nil, fmt.Errorf("карта памяти камеры доступна только у камер OpenIPC")
	}
	if cam.IP == "" {
		return nil, fmt.Errorf("у камеры не задан IP-адрес")
	}
	return cam, nil
}

// do выполняет запрос к HTTP-серверу камеры с Basic-аутентификацией.
//
// Возвращает открытый ответ: закрывать тело — забота вызывающего. Так один и
// тот же помощник годится и для маленьких JSON-ответов CGI, и для потоковой
// отдачи файла записи.
func (s *CameraSDService) do(ctx context.Context, cam *domain.Camera, method, path string, headers map[string]string) (*http.Response, error) {
	url := fmt.Sprintf("http://%s%s", cam.IP, path)
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	username, password := credentialsFromSettings(cam.Settings)
	if username == "" {
		username = "root"
	}
	req.SetBasicAuth(username, password)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := sdHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("камера недоступна: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, fmt.Errorf("неверный логин или пароль камеры")
	}
	return resp, nil
}

// getJSON читает небольшой JSON-ответ CGI камеры.
func (s *CameraSDService) getJSON(ctx context.Context, cam *domain.Camera, path string, out any) error {
	// CGI с опросом карты может отвечать дольше обычного: скрипт обходит
	// каталоги и считает размеры, а карта на 64 ГБ не мгновенна.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := s.do(ctx, cam, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotMajestic
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("камера вернула %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("прочитать ответ: %w", err)
	}
	if len(data) == 0 {
		return fmt.Errorf("камера вернула пустой ответ")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("разобрать ответ камеры: %w", err)
	}
	return nil
}

// sdCardCGI — ответ /cgi-bin/j/sdcard.cgi: состояние карты.
type sdCardCGI struct {
	Present    bool   `json:"present"`
	Mounted    bool   `json:"mounted"`
	Mountpoint string `json:"mountpoint"`
	FS         string `json:"fs"`
	Model      string `json:"model"`
	Health     string `json:"health"`
	TotalKb    int64  `json:"totalKb"`
	UsedKb     int64  `json:"usedKb"`
	AvailKb    int64  `json:"availKb"`
}

// Status читает состояние карты и настройки записи.
func (s *CameraSDService) Status(ctx context.Context, id uuid.UUID) (*CameraSDStatus, error) {
	cam, err := s.cameraFor(ctx, id)
	if err != nil {
		return nil, err
	}
	st := &CameraSDStatus{Supported: true}

	var card sdCardCGI
	if err := s.getJSON(ctx, cam, "/cgi-bin/j/sdcard.cgi", &card); err != nil {
		// Отказ CGI на старой прошивке — не повод скрывать карточку:
		// оператор увидит причину в поле Error.
		st.Error = sdErrorText(err)
		return st, nil
	}
	st.Present = card.Present
	st.Mounted = card.Mounted
	st.Mountpoint = card.Mountpoint
	st.FS = card.FS
	st.Model = card.Model
	st.Health = card.Health
	st.TotalKb = card.TotalKb
	st.UsedKb = card.UsedKb
	st.AvailKb = card.AvailKb

	// Настройки записи — из конфигурации Majestic. Если их не прочитать,
	// состояние карты всё равно полезно, поэтому ошибку только отмечаем.
	client := majesticFor(cam)
	if cfg, err := client.GetConfig(ctx); err == nil {
		if rec, ok := cfg["records"].(map[string]any); ok {
			fillSDRecords(st, rec)
		}
	}
	return st, nil
}

// fillSDRecords переносит раздел records конфигурации в статус.
func fillSDRecords(st *CameraSDStatus, rec map[string]any) {
	if v, ok := rec["enabled"].(bool); ok {
		st.Recording = v
	}
	if v, ok := rec["path"].(string); ok {
		st.Path = v
	}
	if v, ok := rec["filename"].(string); ok {
		st.Filename = v
	}
	if v, ok := rec["split"].(float64); ok {
		st.SplitMin = int(v)
	}
	if v, ok := rec["maxUsage"].(float64); ok {
		st.MaxUsage = int(v)
	}
	if v, ok := rec["mode"].(string); ok {
		st.Mode = v
	}
}

// SetRecords меняет настройки записи на карту.
func (s *CameraSDService) SetRecords(ctx context.Context, id uuid.UUID, in CameraSDRecordSettings) error {
	cam, err := s.cameraFor(ctx, id)
	if err != nil {
		return err
	}
	if in.Enabled == nil && in.SplitMin == nil && in.MaxUsage == nil && in.Mode == nil {
		return fmt.Errorf("не задано ни одной настройки записи")
	}
	rec := map[string]any{}
	if in.Enabled != nil {
		rec["enabled"] = *in.Enabled
	}
	if in.SplitMin != nil {
		// Разбивка клипа: по умолчанию 20 минут; меньше минуты клип
		// получился бы рваным, больше 100 минут Majestic не принимает.
		if *in.SplitMin < 1 || *in.SplitMin > 100 {
			return fmt.Errorf("разбивка клипа должна быть от 1 до 100 минут")
		}
		rec["split"] = *in.SplitMin
	}
	if in.MaxUsage != nil {
		// Лимит заполнения карты в процентах. 100 означало бы, что
		// запись встанет только когда карта кончится: не останется места
		// на файловую систему, и карта перестанет читаться.
		if *in.MaxUsage < 50 || *in.MaxUsage > 98 {
			return fmt.Errorf("лимит заполнения карты должен быть от 50 до 98 процентов")
		}
		rec["maxUsage"] = *in.MaxUsage
	}
	if in.Mode != nil {
		if *in.Mode != "continuous" && *in.Mode != "motion" {
			return fmt.Errorf("режим записи может быть continuous или motion")
		}
		rec["mode"] = *in.Mode
	}
	return majesticFor(cam).SetConfig(ctx, map[string]any{"records": rec})
}

// majesticFor готовит клиента Majestic для камеры.
func majesticFor(cam *domain.Camera) *MajesticClient {
	username, password := credentialsFromSettings(cam.Settings)
	if username == "" {
		username = "root"
	}
	return NewMajesticClient(cam.IP, username, password)
}

// sdErrorText превращает ошибку в понятный оператору текст.
func sdErrorText(err error) string {
	if err == ErrNotMajestic {
		return "прошивка камеры не поддерживает работу с картой через API"
	}
	return err.Error()
}

// recordingsCGI — ответ /cgi-bin/j/recordings.cgi при запросе списка дней.
type recordingsDaysCGI struct {
	Prefix string `json:"prefix"`
	Days   []struct {
		Name  string `json:"name"`
		Clips int    `json:"clips"`
		MTime int64  `json:"mtime"`
	} `json:"days"`
}

// Days возвращает дни, за которые на карте есть записи.
func (s *CameraSDService) Days(ctx context.Context, id uuid.UUID) ([]CameraSDDay, error) {
	cam, err := s.cameraFor(ctx, id)
	if err != nil {
		return nil, err
	}
	var resp recordingsDaysCGI
	// days=1 — в ответе только дни, а не содержимое каждого из них:
	// перечисление клипов по всем дням на заполненной карте шло бы минуты.
	if err := s.getJSON(ctx, cam, "/cgi-bin/j/recordings.cgi?days=1", &resp); err != nil {
		return nil, err
	}
	out := make([]CameraSDDay, 0, len(resp.Days))
	for _, d := range resp.Days {
		if !sdDayRe.MatchString(d.Name) {
			continue
		}
		out = append(out, CameraSDDay{Name: d.Name, Clips: d.Clips, MTime: d.MTime})
	}
	return out, nil
}

// recordingsDayCGI — ответ /cgi-bin/j/recordings.cgi?day=...
type recordingsDayCGI struct {
	Path  string `json:"path"`
	Clips []struct {
		Name  string `json:"name"`
		Size  int64  `json:"size"`
		MTime int64  `json:"mtime"`
	} `json:"clips"`
}

// Clips возвращает клипы за один день.
func (s *CameraSDService) Clips(ctx context.Context, id uuid.UUID, day string) ([]CameraSDClip, error) {
	if !sdDayRe.MatchString(day) {
		return nil, fmt.Errorf("день записи задан не в формате ГГГГ-ММ-ДД")
	}
	cam, err := s.cameraFor(ctx, id)
	if err != nil {
		return nil, err
	}
	var resp recordingsDayCGI
	if err := s.getJSON(ctx, cam, "/cgi-bin/j/recordings.cgi?day="+day, &resp); err != nil {
		return nil, err
	}
	out := make([]CameraSDClip, 0, len(resp.Clips))
	for _, c := range resp.Clips {
		if !sdClipRe.MatchString(c.Name) {
			continue
		}
		out = append(out, CameraSDClip{Name: c.Name, Size: c.Size, MTime: c.MTime})
	}
	return out, nil
}

// recordPrefix возвращает каталог, где камера держит записи.
//
// Берём его из records.path камеры, а не из константы: на разных прошивках
// карта монтируется по-разному, и жёсткий /mnt/mmcblk0p1 однажды разошёлся бы
// с реальностью. В records.path лежит шаблон с %F — отрезаем его до
// каталога-родителя. Результат помним: путь меняется только вместе с
// настройками записи.
func (s *CameraSDService) recordPrefix(ctx context.Context, cam *domain.Camera, id uuid.UUID) string {
	const fallback = "/mnt/mmcblk0p1"
	if v, ok := s.prefix.Load(id); ok {
		if c := v.(cachedPrefix); time.Now().Before(c.expires) {
			return c.path
		}
	}
	prefix := fallback
	if cfg, err := majesticFor(cam).GetConfig(ctx); err == nil {
		if rec, ok := cfg["records"].(map[string]any); ok {
			if p, ok := rec["path"].(string); ok {
				if i := strings.Index(p, "%"); i > 0 {
					p = strings.TrimSuffix(p[:i], "/")
				}
				if strings.HasPrefix(p, "/") && p != "" {
					prefix = p
				}
			}
		}
	}
	s.prefix.Store(id, cachedPrefix{path: prefix, expires: time.Now().Add(sdPrefixTTL)})
	return prefix
}

// OpenFile открывает файл записи на камере для потоковой отдачи браузеру.
//
// Заголовок Range пробрасывается как есть: браузер проигрывает клип кусками
// и без 206-ответа не сможет перемотать запись на нужную минуту.
func (s *CameraSDService) OpenFile(ctx context.Context, id uuid.UUID, day, name, rangeHeader string) (*http.Response, error) {
	// Имя и день приходят из URL: без проверки через них можно было бы
	// попросить у камеры любой файл, а не только запись.
	if !sdDayRe.MatchString(day) {
		return nil, fmt.Errorf("день записи задан не в формате ГГГГ-ММ-ДД")
	}
	if !sdClipRe.MatchString(name) {
		return nil, fmt.Errorf("недопустимое имя файла записи")
	}
	cam, err := s.cameraFor(ctx, id)
	if err != nil {
		return nil, err
	}
	prefix := s.recordPrefix(ctx, cam, id)
	path := prefix + "/" + day + "/" + name
	headers := map[string]string{}
	if rangeHeader != "" {
		headers["Range"] = rangeHeader
	}
	return s.do(ctx, cam, http.MethodGet, path, headers)
}
