package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/rs/zerolog/log"
)

// MCP на камерах OpenIPC.
//
// Majestic (образы ultimate с NPU) поднимает внутри самой камеры MCP-сервер:
// ассистент по адресу http://<камера>/mcp и токену смотрит глазами камеры (кадр
// вместе с объектами, которые камера распознала своим NPU), узнаёт состояние,
// а на камерах с шаговой PTZ-головой — поворачивает и просит камеру следить за
// человеком, машиной или животным.
//
// Наша задача — держать этот доступ под контролем сервера: токен выпускается
// из карточки камеры нашим API, хранится в настройках камеры и наружу не
// отдаётся, а внешний ассистент ходит через наш MCP-сервер (/mcp) и получает
// инструменты камеры его же правами и разграничением доступа.
//
// Важно помнить про приватность: кадры, которые камера отдаёт ассистенту,
// уходят тому, кто этого ассистента обслуживает (обычно — облачный сервис).
// Поэтому MCP включается вручную и только на той камере, где это осознанно
// разрешено.

const (
	// cameraMCPCallTimeout — обычный вызов инструмента. see на 4K-камере
	// отвечает за доли секунды, но на загруженной дольше; запас нужен, чтобы
	// не рвать ответ на середине.
	cameraMCPCallTimeout = 25 * time.Second
	// cameraMCPWaitTimeout — wait_for_event по контракту камеры ждёт до 45
	// секунд; сверху запас на передачу и ответ.
	cameraMCPWaitTimeout = 60 * time.Second
	// cameraMCPManageTimeout — выпуск и отзыв токена: камера отвечает быстро.
	cameraMCPManageTimeout = 10 * time.Second
	// cameraMCPResponseLimit — потолок ответа MCP. Кадр 4K в base64 занимает
	// около 1,4 МБ; шесть мегабайт дают запас и не позволяют камере прислать
	// что угодно в память сервера.
	cameraMCPResponseLimit = 8 << 20
	// cameraMCPDefaultWidth — ширина кадра, если агент её не назвал. По
	// контракту камеры see по умолчанию отдаёт 640, но на SSC338Q без region
	// параметр width не соблюдается и приходит 4K: соблюдаем сами.
	cameraMCPDefaultWidth = 640
)

// Имена инструментов камеры. Совпадают с тем, что отдаёт tools/list;
// в нашем MCP-сервере они называются camera_<имя> (camera_see и т. д.).
const (
	CameraMCPToolSee          = "see"
	CameraMCPToolStatus       = "status"
	CameraMCPToolLook         = "look"
	CameraMCPToolLookAt       = "look_at"
	CameraMCPToolFollow       = "follow"
	CameraMCPToolStop         = "stop"
	CameraMCPToolWaitForEvent = "wait_for_event"
)

// CameraMCPTool — инструмент, который предлагает камера.
type CameraMCPTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// InputSchema — схема аргументов как её отдала камера: отдаём без
	// разбора, чтобы интерфейс не расходился со сборкой прошивки.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// CameraMCPState — состояние MCP на камере и у нас.
type CameraMCPState struct {
	// Supported — прошивка камеры знает MCP (в конфигурации есть раздел mcp).
	Supported bool `json:"supported"`
	// Enabled — mcp.enabled на камере.
	Enabled bool `json:"enabled"`
	// HasToken — токен выпущен нами и сохранён в настройках камеры.
	HasToken bool `json:"has_token"`
	// TokenValid — сохранённый токен камера принимает (проверено tools/list).
	TokenValid bool `json:"token_valid"`
	// URL — адрес MCP камеры: пригодится, если ассистент подключают
	// напрямую. В обычной схеме он ходит через наш /mcp.
	URL string `json:"url,omitempty"`
	// Tools — что камера предлагает сейчас. Пусто, пока нет рабочего токена
	// или MCP выключен: у камеры без моторизованной головы не будет look,
	// look_at, follow и stop.
	Tools []CameraMCPTool `json:"tools,omitempty"`
	// Error — почему не удалось прочитать состояние или проверить токен.
	Error string `json:"error,omitempty"`
}

// CameraMCPResult — результат вызова инструмента камеры.
//
// Текст (JSON-строка от камеры) и картинка раздельно: see, look и look_at
// возвращают кадр вместе с описанием, остальные инструменты — только текст.
type CameraMCPResult struct {
	Text    string
	Image   []byte
	MIME    string
	IsError bool
}

// cameraMCPRepo — что сервису нужно от базы: камера и запись токена.
type cameraMCPRepo interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Camera, error)
	UpdateSettingsKey(ctx context.Context, id uuid.UUID, key string, value any) error
}

// CameraMCPService — управление MCP на камерах и вызовы инструментов.
type CameraMCPService struct {
	repo   cameraMCPRepo
	client *http.Client
}

// NewCameraMCPService создаёт сервис MCP камер.
func NewCameraMCPService(repo *postgres.CameraRepo) *CameraMCPService {
	// Транспорт тот же, что у клиента Majestic: соединение к слабой камере
	// не должно открываться заново на каждый вызов и не должно висеть после.
	return &CameraMCPService{
		repo:   repo,
		client: &http.Client{Transport: majesticTransport},
	}
}

func (s *CameraMCPService) httpClient() *http.Client {
	if s == nil || s.client == nil {
		return &http.Client{Transport: majesticTransport}
	}
	return s.client
}

// cameraMCPCredentials — логин и пароль камеры для служебных запросов к ней
// (Majestic закрывает Basic-авторизацией и API токена, и конфигурацию).
func cameraMCPCredentials(cam *domain.Camera) (string, string) {
	username, password := credentialsFromSettings(cam.Settings)
	if username == "" {
		username = "root"
	}
	return username, password
}

// State отдаёт состояние MCP камеры по её id.
func (s *CameraMCPService) State(ctx context.Context, id uuid.UUID) (*CameraMCPState, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.stateFor(ctx, cam), nil
}

// stateFor читает конфигурацию камеры и проверяет сохранённый токен.
//
// Ошибки камеры не возвращаются как ошибка сервиса: состояние всё равно
// нужно показать оператору вместе с причиной («камера не ответила»,
// «токен не принят»), иначе карточка камеры осталась бы пустой.
func (s *CameraMCPService) stateFor(ctx context.Context, cam *domain.Camera) *CameraMCPState {
	st := &CameraMCPState{}
	if strings.TrimSpace(cam.IP) == "" {
		st.Error = "у камеры не задан IP-адрес"
		return st
	}
	st.URL = "http://" + cam.IP + "/mcp"

	username, password := cameraMCPCredentials(cam)
	majestic := NewMajesticClient(cam.IP, username, password)
	cfg, err := majestic.GetConfig(ctx)
	if err != nil {
		st.Error = "камера не ответила: " + err.Error()
		return st
	}
	mcp, ok := cfg["mcp"].(map[string]any)
	st.Supported = ok
	if !ok {
		// Старый образ: раздела mcp в настройках нет — обновление прошивки
		// и есть путь к функции. Это не ошибка, а ответ «не поддерживается».
		return st
	}
	st.Enabled, _ = mcp["enabled"].(bool)

	token := domain.CameraMCPToken(cam.Settings)
	st.HasToken = token != ""
	if !st.Enabled || !st.HasToken {
		return st
	}

	tools, err := s.ListTools(ctx, cam)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.TokenValid = true
	st.Tools = tools
	return st
}

// Enable включает MCP на камере и выпускает токен.
//
// Токен камеры выдаётся ей самой по запросу с паролем камеры (Basic): так
// оператору не нужно копировать токен руками из веб-интерфейса, а сервер
// сразу получает рабочий доступ. Повторный выпуск отменяет прежний токен —
// поэтому при ошибке сохранения новый токен остаётся только в памяти до
// следующего включения.
func (s *CameraMCPService) Enable(ctx context.Context, id uuid.UUID) (*CameraMCPState, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cam.IP) == "" {
		return nil, errors.New("у камеры не задан IP-адрес")
	}
	username, password := cameraMCPCredentials(cam)
	majestic := NewMajesticClient(cam.IP, username, password)

	cfg, err := majestic.GetConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("камера не ответила: %w", err)
	}
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		return nil, errors.New("прошивка камеры не поддерживает MCP: в настройках нет раздела mcp — нужен образ ultimate и свежая сборка")
	}
	if enabled, _ := mcp["enabled"].(bool); !enabled {
		if err := majestic.SetConfig(ctx, map[string]any{"mcp": map[string]any{"enabled": true}}); err != nil {
			return nil, fmt.Errorf("не удалось включить MCP на камере: %w", err)
		}
	}

	token, err := s.mintToken(ctx, cam.IP, username, password)
	if err != nil {
		return nil, err
	}
	if err := s.repo.UpdateSettingsKey(ctx, id, domain.CameraMCPKey, token); err != nil {
		return nil, fmt.Errorf("токен выпущен, но не сохранён: %w", err)
	}
	if cam.Settings == nil {
		cam.Settings = map[string]any{}
	}
	cam.Settings[domain.CameraMCPKey] = token
	log.Info().Str("camera", cam.Name).Str("camera_id", cam.ID.String()).
		Msg("MCP на камере включён: токен выпущен и сохранён")
	return s.stateFor(ctx, cam), nil
}

// Disable выключает MCP на камере и отзывает токен.
//
// Отзываем именно на камере, а не только забываем у себя: иначе выключение в
// карточке оставляло бы рабочий токен, и тот, кому он уже известен, продолжал
// бы смотреть камерой. Ошибки камеры не отменяют очистку у себя — доступ
// должен закрыться, даже если камера не ответила.
func (s *CameraMCPService) Disable(ctx context.Context, id uuid.UUID) (*CameraMCPState, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	username, password := cameraMCPCredentials(cam)
	majestic := NewMajesticClient(cam.IP, username, password)

	var problems []string
	if err := s.revokeToken(ctx, cam.IP, username, password); err != nil {
		problems = append(problems, "токен на камере не отозван: "+err.Error())
	}
	if err := majestic.SetConfig(ctx, map[string]any{"mcp": map[string]any{"enabled": false}}); err != nil {
		problems = append(problems, "MCP на камере не выключен: "+err.Error())
	}
	if err := s.repo.UpdateSettingsKey(ctx, id, domain.CameraMCPKey, ""); err != nil {
		return nil, fmt.Errorf("не удалось очистить токен: %w", err)
	}
	if cam.Settings != nil {
		delete(cam.Settings, domain.CameraMCPKey)
	}
	log.Info().Str("camera", cam.Name).Str("camera_id", cam.ID.String()).
		Msg("MCP на камере выключен")

	st := s.stateFor(ctx, cam)
	if len(problems) > 0 {
		st.Error = strings.Join(problems, "; ")
	}
	return st, nil
}

// mintToken выпускает новый токен MCP на камере.
func (s *CameraMCPService) mintToken(ctx context.Context, ip, username, password string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cameraMCPManageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ip+"/api/v1/mcp/token", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, password)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("камера не ответила: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("камера отказала в выпуске токена (%d): %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("ответ камеры о токене не разобран: %w", err)
	}
	if strings.TrimSpace(out.Token) == "" {
		return "", errors.New("камера не вернула токен MCP")
	}
	return strings.TrimSpace(out.Token), nil
}

// revokeToken отзывает токен MCP на камере.
func (s *CameraMCPService) revokeToken(ctx context.Context, ip, username, password string) error {
	ctx, cancel := context.WithTimeout(ctx, cameraMCPManageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://"+ip+"/api/v1/mcp/token", nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(username, password)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("камера не ответила: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("камера ответила %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// ListTools спрашивает у камеры список инструментов MCP.
func (s *CameraMCPService) ListTools(ctx context.Context, cam *domain.Camera) ([]CameraMCPTool, error) {
	raw, err := s.rpc(ctx, cam, http.MethodPost, "tools/list", map[string]any{}, cameraMCPManageTimeout)
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("ответ камеры на tools/list не разобран: %w", err)
	}
	tools := make([]CameraMCPTool, 0, len(out.Result.Tools))
	for _, t := range out.Result.Tools {
		tools = append(tools, CameraMCPTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	return tools, nil
}

// CameraMCPErrorText достаёт объяснение отказа из текста камеры.
//
// Инструмент, который камера не умеет, отвечает не JSON-RPC ошибкой, а
// результатом с isError и текстом вида {"error":"This camera cannot turn;
// status says why"} — человеку и ассистенту нужно именно объяснение, а не
// сырой JSON. Живёт здесь, а не в одном из потребителей: и MCP-сервер, и
// помощник в чате показывают причину одинаково.
func CameraMCPErrorText(text string) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &e) == nil && e.Error != "" {
		return e.Error
	}
	if strings.TrimSpace(text) == "" {
		return "камера отказала, не объяснив причину"
	}
	return text
}

// CallByID вызывает инструмент MCP, взяв камеру из базы по идентификатору.
//
// Нужен помощнику в чате: у него есть только номер камеры из запроса, а
// запись с токеном MCP знает лишь серверная служба. Токен не должен
// оказаться в сводке для бота или в ответе клиенту.
func (s *CameraMCPService) CallByID(ctx context.Context, id uuid.UUID, tool string, args map[string]any) (*CameraMCPResult, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if cam == nil {
		return nil, errors.New("камера не найдена")
	}
	return s.Call(ctx, cam, tool, args)
}

// Call вызывает инструмент MCP на камере.
//
// Ошибку самого инструмента камера отдаёт как результат с isError и текстом
// вроде «This camera cannot turn; status says why» — это не сбой связи, а
// объяснение, поэтому оно возвращается как результат, а не как ошибка Go:
// ассистенту нужно видеть причину, а не «500».
func (s *CameraMCPService) Call(ctx context.Context, cam *domain.Camera, tool string, args map[string]any) (*CameraMCPResult, error) {
	if cam == nil {
		return nil, errors.New("камера не указана")
	}
	if domain.CameraMCPToken(cam.Settings) == "" {
		return nil, fmt.Errorf("MCP на камере «%s» не включён: включите его в карточке камеры", cam.Name)
	}
	if args == nil {
		args = map[string]any{}
	}
	timeout := cameraMCPCallTimeout
	if tool == CameraMCPToolWaitForEvent {
		timeout = cameraMCPWaitTimeout
	}
	raw, err := s.rpc(ctx, cam, http.MethodPost, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	}, timeout)
	if err != nil {
		return nil, err
	}

	var out struct {
		Result *struct {
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Data     string `json:"data"`
				MIMEType string `json:"mimeType"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("ответ камеры не разобран: %w", err)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("камера вернула ошибку MCP: %s", out.Error.Message)
	}
	if out.Result == nil {
		return nil, errors.New("камера вернула пустой ответ MCP")
	}

	res := &CameraMCPResult{IsError: out.Result.IsError}
	var texts []string
	for _, c := range out.Result.Content {
		switch c.Type {
		case "text":
			if c.Text != "" {
				texts = append(texts, c.Text)
			}
		case "image":
			if c.Data == "" {
				continue
			}
			img, err := base64.StdEncoding.DecodeString(c.Data)
			if err != nil {
				log.Warn().Err(err).Str("camera", cam.Name).Msg("MCP камеры: картинка не разобрана")
				continue
			}
			res.Image = img
			res.MIME = c.MIMEType
			if res.MIME == "" {
				res.MIME = "image/jpeg"
			}
		}
	}
	res.Text = strings.Join(texts, "\n")

	// Камера на SSC338Q без region отдаёт снимок в родном 4K и параметр
	// width не соблюдает — полтора мегабайта на каждый «посмотри». Поэтому
	// ширину соблюдаем сами: если агент её попросил — уменьшаем до неё, а
	// если нет и region не задан — до ширины по умолчанию (640, как обещает
	// контракт камеры). Кадр с region — крупный план в родном разрешении:
	// его не уменьшаем, пока ширину не назвали явно.
	if len(res.Image) > 0 {
		w := intArg(args["width"])
		if w == 0 && !hasRegion(args) {
			w = cameraMCPDefaultWidth
		}
		if w > 0 {
			if small, err := resizeJPEG(res.Image, w); err == nil {
				res.Image = small
			} else {
				log.Debug().Err(err).Str("camera", cam.Name).
					Msg("MCP камеры: кадр не уменьшен, отдаём как есть")
			}
		}
	}
	return res, nil
}

// hasRegion сообщает, просил ли агент крупный план части кадра.
func hasRegion(args map[string]any) bool {
	switch v := args["region"].(type) {
	case []float64:
		return len(v) > 0
	case []any:
		return len(v) > 0
	}
	return false
}

// rpc делает запрос к MCP-серверу камеры и возвращает сырой JSON-RPC ответ.
func (s *CameraMCPService) rpc(ctx context.Context, cam *domain.Camera, method, rpcMethod string, params map[string]any, timeout time.Duration) ([]byte, error) {
	if strings.TrimSpace(cam.IP) == "" {
		return nil, errors.New("у камеры не задан IP-адрес")
	}
	token := domain.CameraMCPToken(cam.Settings)
	if token == "" {
		return nil, fmt.Errorf("MCP на камере «%s» не включён", cam.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  rpcMethod,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+cam.IP+"/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Камера отвечает обычным JSON, но по контракту MCP клиент обязан
	// принимать и поток событий: заголовок оставляем как положено.
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("камера не ответила: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, cameraMCPResponseLimit))
	if err != nil {
		return nil, fmt.Errorf("ответ камеры не прочитан: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, errors.New("камера не приняла токен MCP (401): вероятно, токен выпущен заново — включите MCP в карточке камеры ещё раз")
	case http.StatusNotFound:
		return nil, errors.New("MCP на камере выключен (404): включите его в карточке камеры")
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("камера ответила %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return extractJSONRPC(data), nil
}

// extractJSONRPC достаёт JSON из ответа MCP: камера может ответить как одним
// JSON-телом, так и потоком событий (SSE, строки «data: …»). Разбирать второй
// вариант нужно уже сейчас: это штатный ответ Streamable HTTP, и смена
// поведения на камере не должна ломать наш сервер.
func extractJSONRPC(data []byte) []byte {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] == '{' {
		return trimmed
	}
	var last []byte
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[len("data:"):])
			if len(payload) > 0 && payload[0] == '{' {
				last = payload
			}
		}
	}
	if last != nil {
		return last
	}
	return trimmed
}

// intArg читает целое из аргументов инструмента: в JSON числа приходят как
// float64, но вызов из Go может передать и int.
func intArg(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}
