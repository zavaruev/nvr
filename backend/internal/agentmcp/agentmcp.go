// Package agentmcp serves the NVR's MCP endpoint: one tool surface over the
// same handlers and services the REST API uses, so external agents (Hermes,
// the voice gateway, OpenCode) can see the cameras and act on them.
//
// The tools deliberately reuse the existing HTTP handlers in-process instead
// of re-implementing their logic: the answer an agent gets must be the answer
// the web UI gets, and a second copy of the rules would drift. What this
// package adds is the MCP transport, the tool schemas, and the per-tool
// permission check (the REST routes get theirs from the rights middleware,
// which cannot see tool names).
package agentmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/jwtauth/v5"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nvr/backend/internal/api/handlers"
	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
	"github.com/nvr/backend/internal/telegrambot"
)

// CameraLister читает реестр камер. Его реализует *service.CameraService.
//
// Интерфейс, а не конкретный сервис: инструменту нужно одно чтение, а в
// тестах достаточно заглушки со списком камер.
type CameraLister interface {
	List(ctx context.Context) ([]domain.Camera, error)
}

// LivePreview отдаёт текущий кадр камеры. Его реализует
// *service.CameraPreviewService.
//
// Интерфейс, а не готовый сервис: инструменту нужен один вызов, а в тестах
// достаточно заглушки, отдающей байты JPEG или ошибку.
type LivePreview interface {
	LiveFrame(ctx context.Context, id uuid.UUID, width int) ([]byte, string, error)
}

// Options собирает всё, что нужно инструментам.
//
// Обработчики передаются функциями, а не готовыми типами: это те же методы,
// что обслуживают REST, и подменять их в тестах нужно без постройки всего
// окружения. Остальные поля нужны медиа-инструментам, которым нет прямого
// REST-адреса.
type Options struct {
	// REST-обработчики, переиспользуемые как есть.
	CamerasList     http.HandlerFunc
	EventsList      http.HandlerFunc
	FacesList       http.HandlerFunc
	FaceAppearances http.HandlerFunc
	ArchiveSearch   http.HandlerFunc
	WatchList       http.HandlerFunc
	WatchCreate     http.HandlerFunc
	WatchUpdate     http.HandlerFunc
	WatchDelete     http.HandlerFunc
	AssistantAsk    http.HandlerFunc

	// Медиа: последний снимок и клип камеры.
	Cameras CameraLister
	// Preview отдаёт живой кадр с камеры тем же путём, что и плитка
	// веб-интерфейса. Nil — инструмент показывает только снимок события.
	Preview LivePreview
	// BotStore отдаёт последний снимок/клип камеры из базы событий.
	BotStore *telegrambot.PGStore
	Storage  *service.StorageService
	// Guard ограничивает доступ к камерам так же, как REST.
	Guard *handlers.AccessGuard
	// TokenAuth подписывает короткоживущие ссылки на файлы архива.
	TokenAuth *jwtauth.JWTAuth
	// PublicURL — адрес сервера, каким его видят клиенты. Пусто — ссылки
	// будут относительными.
	PublicURL string
}

// Handler возвращает HTTP-обработчик MCP (Streamable HTTP).
//
// Stateless: у каждого запроса свой контекст авторизации, а серверных
// сообщений клиенту у нас нет, так что сессию хранить незачем.
func Handler(o Options) http.Handler {
	server := NewServer(o)
	h := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	// Ассистент внутри MCP может отвечать до 60 секунд, а у сервера
	// WriteTimeout 30: без продления срока записи на этом маршруте готовый
	// ответ теряется по дороге к клиенту.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(mcpWriteBudget))
		h.ServeHTTP(w, r)
	})
}

// mcpWriteBudget покрывает ответ ассистента (60 с) с запасом на сериализацию.
const mcpWriteBudget = 75 * time.Second

// NewServer собирает MCP-сервер со всеми инструментами.
func NewServer(o Options) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "nvr", Version: "v1"}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "cameras_list",
		Description: "Список камер сервера: id, имя, состояние, поддержка PTZ.",
	}, o.camerasList)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "camera_snapshot",
		Description: "Текущий кадр с камеры сейчас. Если камера его не отдала — последний снимок события за сутки. Камеру можно назвать именем или id.",
	}, o.cameraSnapshot)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "camera_clip",
		Description: "Последняя запись камеры за сутки: метаданные и короткая ссылка на видеофайл.",
	}, o.cameraClip)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "events_list",
		Description: "События детекции с фильтрами по камере, времени, классу объекта и тексту.",
	}, o.eventsList)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "faces_list",
		Description: "Справочник известных лиц: id, имя, есть ли эталонный вектор.",
	}, o.facesList)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "face_appearances",
		Description: "Где и когда видели человека: кадры за период с камерой, временем и похожестью. Отвечает на «где он и когда приходил».",
	}, o.faceAppearances)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "archive_search",
		Description: "Поиск по архиву словами и смыслом: «чёрная машина у калитки». Возвращает найденные события.",
	}, o.archiveSearch)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "assistant_ask",
		Description: "Спросить помощника NVR обычными словами. Он умеет смотреть сводку, кадры (зрение) и присылать файл с камеры.",
	}, o.assistantAsk)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "watch_tasks_list",
		Description: "Задачи наблюдения текущего пользователя: критерии, состояние, сколько раз сработала.",
	}, o.watchTasksList)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "watch_task_create",
		Description: "Поставить наблюдение: сообщить, когда событие совпадёт с критериями (камера, класс, цвет, человек, лицо, смысл). Уведомление придёт владельцу токена push-сообщением: текст и идентификаторы события, без снимка и клипа.",
	}, o.watchTaskCreate)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "watch_task_update",
		Description: "Изменить задачу наблюдения: заголовок, включить/выключить, задержку повторов.",
	}, o.watchTaskUpdate)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "watch_task_delete",
		Description: "Удалить задачу наблюдения.",
	}, o.watchTaskDelete)

	return s
}

// --- помощники ---

// requirePerm проверяет право вошедшего пользователя.
//
// Пользователь приходит из middleware.RequirePermission, которое висит на
// самом /mcp: оно не знает имён инструментов, поэтому проверку права
// делает каждый инструмент сам.
func requirePerm(ctx context.Context, perm string) (*domain.User, error) {
	u := middleware.UserFromContext(ctx)
	if u == nil {
		return nil, errors.New("нет пользователя: инструмент доступен только после входа")
	}
	if u.Blocked {
		return nil, errors.New("учётная запись заблокирована")
	}
	if !u.HasPermission(perm) {
		return nil, fmt.Errorf("недостаточно прав: %s", perm)
	}
	return u, nil
}

// newRequest строит внутренний запрос с контекстом вызывающего.
//
// Контекст важен: обработчики берут из него пользователя и его права, а
// медиа-инструменты ещё и claims для подписи ссылки.
func newRequest(ctx context.Context, method, target string, body io.Reader) *http.Request {
	return httptest.NewRequest(method, target, body).WithContext(ctx)
}

// call выполняет существующий REST-обработчик в процессе и разбирает ответ.
//
// Так инструмент и REST отвечают одинаково: логика живёт в одном месте, а
// MCP добавляет только схему и права. Ошибка обработчика (4xx/5xx) несёт его
// собственный текст на русском, а не «внутренняя ошибка MCP».
func call(ctx context.Context, h http.HandlerFunc, method, target string, body any, params map[string]string) (map[string]any, error) {
	if h == nil {
		return nil, fmt.Errorf("инструмент не настроен: обработчик %s %s не подключён", method, target)
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req := newRequest(ctx, method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if len(params) > 0 {
		rctx := chi.NewRouteContext()
		for k, v := range params {
			rctx.URLParams.Add(k, v)
		}
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}

	rec := httptest.NewRecorder()
	h(rec, req)

	out := map[string]any{}
	raw := rec.Body.Bytes()
	if len(raw) > 0 {
		// Разбираем в any, а не сразу в map: часть обработчиков отвечает
		// массивом верхнего уровня (список камер), и раньше такой ответ
		// целиком превращался в строку raw, которую клиенту приходилось
		// разбирать второй раз. Массив заворачивается в items, чтобы
		// инструмент назвал поле по смыслу.
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			out = map[string]any{"raw": string(raw)}
		} else if m, ok := decoded.(map[string]any); ok {
			out = m
		} else {
			out = map[string]any{"items": decoded}
		}
	}
	if rec.Code >= http.StatusBadRequest {
		if msg, ok := out["error"].(string); ok && msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("HTTP %d", rec.Code)
	}
	return out, nil
}

// findCamera находит камеру по id, точному имени или части имени.
func (o *Options) findCamera(ctx context.Context, ref string) (*domain.Camera, error) {
	if o.Cameras == nil {
		return nil, errors.New("реестр камер недоступен")
	}
	cams, err := o.Cameras.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("не удалось прочитать камеры: %w", err)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("не названа камера")
	}
	if id, err := uuid.Parse(ref); err == nil {
		for i := range cams {
			if cams[i].ID == id {
				return &cams[i], nil
			}
		}
		return nil, fmt.Errorf("камеры с id %s нет", id)
	}
	low := strings.ToLower(ref)
	// Точное имя важнее частичного, но внутри одного уровня совпадение
	// должно быть единственным: два «Подъезда» - это не повод взять
	// первый по порядку создания, а повод переспросить.
	var exact, partial []domain.Camera
	for _, c := range cams {
		// Камера, которую вызывающий не видит, не участвует и в выборе:
		// иначе её имя угадывалось бы через ответ инструмента.
		if !o.allowsCamera(ctx, c.ID) {
			continue
		}
		name := strings.ToLower(c.Name)
		switch {
		case name == low:
			exact = append(exact, c)
		case strings.Contains(name, low):
			partial = append(partial, c)
		}
	}
	candidates := exact
	if len(candidates) == 0 {
		candidates = partial
	}
	if len(candidates) == 1 {
		c := candidates[0]
		return &c, nil
	}
	if len(candidates) > 1 {
		parts := make([]string, 0, len(candidates))
		for _, c := range candidates {
			// Скрытые камеры не выдаём даже в подсказке.
			if o.allowsCamera(ctx, c.ID) {
				parts = append(parts, fmt.Sprintf("%s (%s)", c.Name, c.ID))
			}
		}
		if len(parts) > 0 {
			return nil, fmt.Errorf("камера «%s» неоднозначна: подходят %s. Назови id или более точное имя",
				ref, strings.Join(parts, ", "))
		}
	}
	names := make([]string, 0, len(cams))
	for _, c := range cams {
		if o.allowsCamera(ctx, c.ID) {
			names = append(names, c.Name)
		}
	}
	return nil, fmt.Errorf("камера «%s» не найдена. Есть: %s", ref, strings.Join(names, ", "))
}

// allowsCamera спрашивает у AccessGuard, видит ли пользователь камеру.
func (o *Options) allowsCamera(ctx context.Context, id uuid.UUID) bool {
	if o.Guard == nil {
		return true // проверки не настроены (тесты, урезанная сборка)
	}
	return o.Guard.Allows(newRequest(ctx, http.MethodGet, "/", nil), id)
}

// mediaURL подписывает ссылку на файл записи короткоживущим токеном.
//
// Долгий API-ключ в URL не попадает: ссылка может оказаться в переписке
// и в журналах. Claims берутся у вызывающего, срок жизни — пять минут,
// так что ссылка не переживёт ход разговора.
func (o *Options) mediaURL(ctx context.Context, path string) (string, error) {
	if o.TokenAuth == nil {
		return "", errors.New("подпись ссылок не настроена")
	}
	_, claims, err := jwtauth.FromContext(ctx)
	if err != nil {
		return "", fmt.Errorf("нет токена в запросе: %w", err)
	}
	userID, _ := claims["user_id"]
	if userID == nil {
		return "", errors.New("в токене нет пользователя")
	}
	now := time.Now()
	// Только пользователь и конкретная запись: если положить сюда все
	// утверждения вызывающего, пятиминутная ссылка на клип станет
	// полноценной сессией аккаунта. auth.go отвергает такой токен на всех
	// обычных маршрутах, а здесь он годится ровно для path.
	next := map[string]any{
		"user_id":   userID,
		"clip_path": path,
		"iat":       now.Unix(),
		"exp":       now.Add(5 * time.Minute).Unix(),
	}

	_, token, err := o.TokenAuth.Encode(next)
	if err != nil {
		return "", fmt.Errorf("не удалось подписать ссылку: %w", err)
	}
	base := strings.TrimRight(strings.TrimSpace(o.PublicURL), "/")
	return base + "/api/v1/recordings/file?path=" + url.QueryEscape(path) + "&jwt=" + url.QueryEscape(token), nil
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	return nil, v, nil
}

// --- инструменты ---

type camerasListIn struct{}

func (o *Options) camerasList(ctx context.Context, _ *mcp.CallToolRequest, _ camerasListIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermCamerasView); err != nil {
		return nil, nil, err
	}
	res, err := call(ctx, o.CamerasList, http.MethodGet, "/api/v1/cameras", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	// REST отвечает массивом, и call кладёт его в items: инструменту нужно
	// осмысленное имя поля, а не обёртка транспорта.
	if items, ok := res["items"]; ok {
		return jsonResult(map[string]any{"cameras": items})
	}
	return jsonResult(res)
}

type eventsListIn struct {
	Camera      string `json:"camera,omitempty" jsonschema:"имя или id камеры; пусто — все доступные"`
	From        string `json:"from,omitempty" jsonschema:"начало периода: 2026-12-07 (весь день), 2026-12-07T15:04:05 или RFC3339"`
	To          string `json:"to,omitempty" jsonschema:"конец периода; дата без времени значит весь день включительно"`
	ObjectClass string `json:"object_class,omitempty" jsonschema:"класс объекта: person, car, ..."`
	Search      string `json:"search,omitempty" jsonschema:"поиск по тексту: подпись, номер, имя"`
	Page        int    `json:"page,omitempty" jsonschema:"страница, с 1"`
	PageSize    int    `json:"page_size,omitempty" jsonschema:"размер страницы, до 100"`
}

// normalizeTimeBound приводит время к RFC3339.
//
// REST-обработчик событий читает только RFC3339 и секунды Unix, а инструмент
// обещает и «2026-12-07»: непрочитанное ограничение он молча выбрасывает, и
// поиск отвечает за все времена. Дата без времени понимается в часовом поясе
// сервера; для конца периода берётся конец дня, потому что запрос в БД
// сравнивает timestamp <= to.
func normalizeTimeBound(raw string, endOfDay bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Format(time.RFC3339), nil
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", raw, time.Local); err == nil {
		return t.Format(time.RFC3339), nil
	}
	if d, err := time.ParseInLocation("2006-01-02", raw, time.Local); err == nil {
		if endOfDay {
			d = d.AddDate(0, 0, 1).Add(-time.Nanosecond)
		}
		return d.Format(time.RFC3339), nil
	}
	return "", fmt.Errorf("время «%s» не понято: нужен 2026-12-07, 2026-12-07T15:04:05 или RFC3339", raw)
}

func (o *Options) eventsList(ctx context.Context, _ *mcp.CallToolRequest, in eventsListIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	q := url.Values{}
	if in.Camera != "" {
		cam, err := o.findCamera(ctx, in.Camera)
		if err != nil {
			return nil, nil, err
		}
		q.Set("camera_id", cam.ID.String())
	}
	from, err := normalizeTimeBound(in.From, false)
	if err != nil {
		return nil, nil, err
	}
	to, err := normalizeTimeBound(in.To, true)
	if err != nil {
		return nil, nil, err
	}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	if in.ObjectClass != "" {
		q.Set("object_class", in.ObjectClass)
	}
	if in.Search != "" {
		q.Set("search", in.Search)
	}
	if in.Page > 0 {
		q.Set("page", strconv.Itoa(in.Page))
	}
	if in.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(in.PageSize))
	}
	res, err := call(ctx, o.EventsList, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type facesListIn struct {
	All bool `json:"all,omitempty" jsonschema:"показать и отключённые лица"`
}

func (o *Options) facesList(ctx context.Context, _ *mcp.CallToolRequest, in facesListIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	target := "/api/v1/faces"
	if in.All {
		target += "?all=true"
	}
	res, err := call(ctx, o.FacesList, http.MethodGet, target, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type faceAppearancesIn struct {
	Person string  `json:"person,omitempty" jsonschema:"имя человека из справочника лиц"`
	FaceID string  `json:"face_id,omitempty" jsonschema:"id лица, если имя неизвестно"`
	Days   int     `json:"days,omitempty" jsonschema:"за сколько дней искать, по умолчанию 30"`
	Min    float64 `json:"min,omitempty" jsonschema:"минимальная похожесть 0..1, по умолчанию порог распознавания"`
	Limit  int     `json:"limit,omitempty" jsonschema:"сколько кадров вернуть, до 200"`
}

func (o *Options) faceAppearances(ctx context.Context, _ *mcp.CallToolRequest, in faceAppearancesIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	id := strings.TrimSpace(in.FaceID)
	if id == "" {
		if strings.TrimSpace(in.Person) == "" {
			return nil, nil, errors.New("назови человека или id лица")
		}
		list, err := call(ctx, o.FacesList, http.MethodGet, "/api/v1/faces?all=true", nil, nil)
		if err != nil {
			return nil, nil, err
		}
		faces, _ := list["faces"].([]any)
		low := strings.ToLower(strings.TrimSpace(in.Person))
		// Как и у камер: точное имя важнее частичного, но внутри уровня
		// совпадение должно быть единственным - двух «Кать» нельзя
		// различить по порядку в справочнике.
		var exactIDs, partialIDs []string
		var exactNames, partialNames []string
		for _, raw := range faces {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name := fmt.Sprint(f["name"])
			fid := fmt.Sprint(f["id"])
			switch {
			case strings.ToLower(strings.TrimSpace(name)) == low:
				exactIDs, exactNames = append(exactIDs, fid), append(exactNames, name)
			case strings.Contains(strings.ToLower(name), low):
				partialIDs, partialNames = append(partialIDs, fid), append(partialNames, name)
			}
		}
		ids, names := exactIDs, exactNames
		if len(ids) == 0 {
			ids, names = partialIDs, partialNames
		}
		switch len(ids) {
		case 1:
			id = ids[0]
		case 0:
			return nil, nil, fmt.Errorf("человека «%s» нет в справочнике лиц", in.Person)
		default:
			return nil, nil, fmt.Errorf("человек «%s» неоднозначен: подходят %s. Уточни имя или назови face_id",
				in.Person, strings.Join(names, ", "))
		}
	}
	q := url.Values{}
	if in.Days > 0 {
		q.Set("days", strconv.Itoa(in.Days))
	}
	if in.Min > 0 {
		q.Set("min", strconv.FormatFloat(in.Min, 'f', -1, 64))
	}
	if in.Limit > 0 {
		q.Set("limit", strconv.Itoa(in.Limit))
	}
	target := "/api/v1/faces/" + url.PathEscape(id) + "/appearances?" + q.Encode()
	res, err := call(ctx, o.FaceAppearances, http.MethodGet, target, nil, map[string]string{"id": id})
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type archiveSearchIn struct {
	Query    string  `json:"query" jsonschema:"фраза обычными словами: «чёрная машина у калитки»"`
	Date     string  `json:"date,omitempty" jsonschema:"один день, 2026-12-07"`
	FromDate string  `json:"from_date,omitempty" jsonschema:"начало периода"`
	ToDate   string  `json:"to_date,omitempty" jsonschema:"конец периода"`
	Limit    int     `json:"limit,omitempty"`
	MinScore float64 `json:"min_score,omitempty"`
}

func (o *Options) archiveSearch(ctx context.Context, _ *mcp.CallToolRequest, in archiveSearchIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermArchiveView); err != nil {
		return nil, nil, err
	}
	q := url.Values{}
	q.Set("q", in.Query)
	if in.Date != "" {
		q.Set("date", in.Date)
	}
	if in.FromDate != "" {
		q.Set("from_date", in.FromDate)
	}
	if in.ToDate != "" {
		q.Set("to_date", in.ToDate)
	}
	if in.Limit > 0 {
		q.Set("limit", strconv.Itoa(in.Limit))
	}
	if in.MinScore > 0 {
		q.Set("min_score", strconv.FormatFloat(in.MinScore, 'f', -1, 64))
	}
	res, err := call(ctx, o.ArchiveSearch, http.MethodGet, "/api/v1/archive/search?"+q.Encode(), nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type assistantAskIn struct {
	Text string `json:"text" jsonschema:"вопрос словами, как в приложении"`
}

func (o *Options) assistantAsk(ctx context.Context, _ *mcp.CallToolRequest, in assistantAskIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(in.Text) == "" {
		return nil, nil, errors.New("пустой вопрос")
	}
	res, err := call(ctx, o.AssistantAsk, http.MethodPost, "/api/v1/assistant/ask", map[string]string{"text": in.Text}, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type watchListIn struct{}

func (o *Options) watchTasksList(ctx context.Context, _ *mcp.CallToolRequest, _ watchListIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	res, err := call(ctx, o.WatchList, http.MethodGet, "/api/v1/watch-tasks", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type watchCreateIn struct {
	Title          string   `json:"title,omitempty" jsonschema:"короткое название задачи"`
	SourceText     string   `json:"source_text,omitempty" jsonschema:"фраза, из которой поставили задачу"`
	CameraIDs      []string `json:"camera_ids,omitempty" jsonschema:"id камер, где искать"`
	DetectionKinds []string `json:"detection_kinds,omitempty" jsonschema:"виды событий: object, face, plate, ..."`
	ObjectClasses  []string `json:"object_classes,omitempty" jsonschema:"классы объектов: person, car, ..."`
	Colors         []string `json:"colors,omitempty"`
	PersonNames    []string `json:"person_names,omitempty" jsonschema:"имена людей из справочника лиц"`
	FaceIDs        []string `json:"face_ids,omitempty" jsonschema:"id лиц из справочника"`
	QueryText      string   `json:"query_text,omitempty" jsonschema:"смысловой критерий словами (нужен semantic)"`
	Semantic       *bool    `json:"semantic,omitempty"`
	MinScore       *float64 `json:"min_score,omitempty"`
	CooldownMin    *int     `json:"cooldown_minutes,omitempty"`
	Once           *bool    `json:"once,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty" jsonschema:"когда задача истекает, RFC3339"`
}

func (o *Options) watchTaskCreate(ctx context.Context, _ *mcp.CallToolRequest, in watchCreateIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsManage); err != nil {
		return nil, nil, err
	}
	ids, err := o.scopedCameraIDs(ctx, in.CameraIDs)
	if err != nil {
		return nil, nil, err
	}
	body := map[string]any{
		"title":           in.Title,
		"source_text":     in.SourceText,
		"camera_ids":      ids,
		"detection_kinds": in.DetectionKinds,
		"object_classes":  in.ObjectClasses,
		"colors":          in.Colors,
		"person_names":    in.PersonNames,
		"face_ids":        nonNilUUIDs(in.FaceIDs),
		"query_text":      in.QueryText,
		// В приложении адресат — владелец токена; сервер сам подставит его
		// в target, но channel должен быть назван.
		"channel": "push",
	}
	if in.Semantic != nil {
		body["semantic"] = *in.Semantic
	}
	if in.MinScore != nil {
		body["min_score"] = *in.MinScore
	}
	if in.CooldownMin != nil {
		body["cooldown_minutes"] = *in.CooldownMin
	}
	if in.Once != nil {
		body["once"] = *in.Once
	}
	if in.ExpiresAt != "" {
		body["expires_at"] = in.ExpiresAt
	}
	res, err := call(ctx, o.WatchCreate, http.MethodPost, "/api/v1/watch-tasks", body, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type watchUpdateIn struct {
	ID       string  `json:"id" jsonschema:"id задачи"`
	Title    *string `json:"title,omitempty"`
	Active   *bool   `json:"active,omitempty"`
	Cooldown *int    `json:"cooldown_minutes,omitempty"`
}

func (o *Options) watchTaskUpdate(ctx context.Context, _ *mcp.CallToolRequest, in watchUpdateIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsManage); err != nil {
		return nil, nil, err
	}
	if _, err := uuid.Parse(in.ID); err != nil {
		return nil, nil, errors.New("некорректный id задачи")
	}
	body := map[string]any{}
	if in.Title != nil {
		body["title"] = *in.Title
	}
	if in.Active != nil {
		body["active"] = *in.Active
	}
	if in.Cooldown != nil {
		body["cooldown_minutes"] = *in.Cooldown
	}
	res, err := call(ctx, o.WatchUpdate, http.MethodPatch, "/api/v1/watch-tasks/"+in.ID, body, map[string]string{"id": in.ID})
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(res)
}

type watchDeleteIn struct {
	ID string `json:"id" jsonschema:"id задачи"`
}

func (o *Options) watchTaskDelete(ctx context.Context, _ *mcp.CallToolRequest, in watchDeleteIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsManage); err != nil {
		return nil, nil, err
	}
	if _, err := uuid.Parse(in.ID); err != nil {
		return nil, nil, errors.New("некорректный id задачи")
	}
	if _, err := call(ctx, o.WatchDelete, http.MethodDelete, "/api/v1/watch-tasks/"+in.ID, nil, map[string]string{"id": in.ID}); err != nil {
		return nil, nil, err
	}
	return jsonResult(map[string]any{"ok": true, "deleted": in.ID})
}

// nonNilUUIDs возвращает пустой список, а не null: сервер отличает
// «критерий не задан» (nil) от пустого списка, и nil в JSON от агента
// выглядел бы как явное «ничего».
func nonNilUUIDs(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return in
}

// scopedCameraIDs проверяет камеры задачи наблюдения и сводит пустой список
// к тому, что владелец токена видит сейчас.
//
// Пустой список в API значит «любая камера»: подписка с чужим id или без
// списка присылала бы адресату события с камер, которых он не видит.
func (o *Options) scopedCameraIDs(ctx context.Context, ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("камера «%s»: нужен id камеры", raw)
		}
		if !o.allowsCamera(ctx, id) {
			return nil, fmt.Errorf("камера %s недоступна", id)
		}
		if !seen[id.String()] {
			seen[id.String()] = true
			out = append(out, id.String())
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	if o.Cameras == nil {
		return nil, errors.New("список камер недоступен: назови камеры явно")
	}
	cams, err := o.Cameras.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("не удалось прочитать камеры: %w", err)
	}
	for _, c := range cams {
		if o.allowsCamera(ctx, c.ID) {
			out = append(out, c.ID.String())
		}
	}
	if len(out) == 0 {
		return nil, errors.New("не видно ни одной камеры")
	}
	return out, nil
}

type cameraSnapshotIn struct {
	Camera string `json:"camera" jsonschema:"имя или id камеры"`
}

// snapshotWindow — насколько назад ищем последний снимок. Сутки
// покрывают «что сейчас», а старее агент спросит у архива по времени.
const snapshotWindow = 24 * time.Hour

func (o *Options) cameraSnapshot(ctx context.Context, _ *mcp.CallToolRequest, in cameraSnapshotIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermEventsView); err != nil {
		return nil, nil, err
	}
	cam, err := o.findCamera(ctx, in.Camera)
	if err != nil {
		return nil, nil, err
	}
	if !o.allowsCamera(ctx, cam.ID) {
		return nil, nil, fmt.Errorf("камера «%s» недоступна этому пользователю", cam.Name)
	}

	// Сначала живой кадр: на «покажи камеру» ждут «сейчас», а не последнее
	// событие. Раньше инструмент читал только снимок события и отдавал кадр
	// часовой давности при полностью живой камере.
	var liveErr error
	if o.Preview != nil {
		pctx, cancel := context.WithTimeout(ctx, service.PreviewRequestTimeout)
		data, mime, err := o.Preview.LiveFrame(pctx, cam.ID, 0)
		cancel()
		if err == nil && len(data) > 0 {
			if mime == "" {
				// Тип нужен клиенту MCP, а пустой MIME оставил бы картинку
				// без типа: живой кадр сервиса всегда JPEG.
				mime = "image/jpeg"
			}
			caption := fmt.Sprintf("Камера «%s», живой кадр %s",
				cam.Name, time.Now().Format("02.01.2006 15:04:05"))
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: caption},
				&mcp.ImageContent{Data: data, MIMEType: mime},
			}}, nil, nil
		}
		if err != nil {
			liveErr = err
		} else if len(data) == 0 {
			// Сервис по контракту пустой кадр без ошибки не отдаёт, но
			// такой ответ всё равно нельзя выдать за успех, а причину
			// отказа ниже нужно назвать — и в ошибке, и в подписи.
			liveErr = errors.New("камера отдала пустой кадр")
		}
	}

	// Причина неудачи живого кадра идёт дальше в каждую ветку: если снимка
	// тоже нет, ошибка без неё прячет, почему кадра нет вообще; если снимок
	// нашёлся, подпись обязана предупредить, что это не «сейчас».
	liveNote := ""
	if liveErr != nil {
		liveNote = fmt.Sprintf("живой кадр не получен (%v), ", liveErr)
	}

	if o.BotStore == nil || o.Storage == nil {
		if liveErr != nil {
			return nil, nil, fmt.Errorf("живой кадр не получен: %w", liveErr)
		}
		return nil, nil, errors.New("хранилище событий недоступно")
	}
	snap, err := o.BotStore.LatestSnapshot(ctx, cam.ID, time.Now().Add(-snapshotWindow))
	if err != nil {
		return nil, nil, fmt.Errorf("%sне удалось прочитать снимок события: %w", liveNote, err)
	}
	if snap == nil {
		return nil, nil, fmt.Errorf("%sснимков за сутки с камеры «%s» нет", liveNote, cam.Name)
	}
	data, _, err := o.Storage.ReadStoredFile(ctx, snap.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("%sне удалось открыть файл снимка события: %w", liveNote, err)
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("%sфайл снимка события пуст", liveNote)
	}
	mime := "image/jpeg"
	if strings.HasSuffix(strings.ToLower(snap.Path), ".png") {
		mime = "image/png"
	}
	// Подпись запасного снимка обязана с первого взгляда отличаться от
	// живого кадра: именно снимок события под видом «сейчас» и был багом.
	caption := fmt.Sprintf("Камера «%s», снимок события %s (не текущий кадр)", cam.Name, snap.Time.Format("02.01.2006 15:04:05"))
	if liveErr != nil {
		caption = fmt.Sprintf("Живой кадр не получен (%v). %s", liveErr, caption)
	}
	if snap.Class != "" {
		caption += ", класс " + snap.Class
	}
	if snap.Caption != "" {
		caption += ": " + snap.Caption
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: caption},
		&mcp.ImageContent{Data: data, MIMEType: mime},
	}}, nil, nil
}

type cameraClipIn struct {
	Camera       string `json:"camera" jsonschema:"имя или id камеры"`
	SinceMinutes int    `json:"since_minutes,omitempty" jsonschema:"за сколько минут искать запись, по умолчанию сутки"`
}

func (o *Options) cameraClip(ctx context.Context, _ *mcp.CallToolRequest, in cameraClipIn) (*mcp.CallToolResult, any, error) {
	if _, err := requirePerm(ctx, domain.PermArchiveView); err != nil {
		return nil, nil, err
	}
	cam, err := o.findCamera(ctx, in.Camera)
	if err != nil {
		return nil, nil, err
	}
	if !o.allowsCamera(ctx, cam.ID) {
		return nil, nil, fmt.Errorf("камера «%s» недоступна этому пользователю", cam.Name)
	}
	if o.BotStore == nil {
		return nil, nil, errors.New("хранилище событий недоступно")
	}
	window := snapshotWindow
	if in.SinceMinutes > 0 {
		window = time.Duration(in.SinceMinutes) * time.Minute
	}
	clip, err := o.BotStore.LatestClip(ctx, cam.ID, time.Now().Add(-window))
	if err != nil {
		return nil, nil, fmt.Errorf("не удалось прочитать запись: %w", err)
	}
	if clip == nil {
		return nil, nil, fmt.Errorf("за %s записей с камеры «%s» нет", window, cam.Name)
	}
	out := map[string]any{
		"camera":       cam.Name,
		"recording_id": clip.ID,
		"start":        clip.Start.Format(time.RFC3339),
		"duration_s":   clip.Duration,
		"size_bytes":   clip.Size,
		"trigger":      clip.Trigger,
	}
	if link, err := o.mediaURL(ctx, clip.Path); err == nil {
		out["url"] = link
		out["url_note"] = "ссылка подписана правами вызывающего и живёт 5 минут"
	} else {
		out["url_error"] = err.Error()
	}
	return jsonResult(out)
}
