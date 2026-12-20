package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HomeAssistantService — связь с Home Assistant по его REST API.
//
// Зачем отдельная служба, а не HTTP-действие с адресом в каждом правиле.
// Оператору нужно выбрать «реле ворот» из списка сущностей, а не вписывать
// в каждое правило URL сервиса и долгосрочный токен (и хранить его в
// десятке мест). Адрес и токен задаются один раз, а сценарий ссылается на
// сущность: switch.door_open_4.
//
// Настройки лежат в server_settings под своим ключом, а не в общих
// настройках сервера: токен не должен уезжать наружу вместе с /settings,
// который читают все, у кого есть право на просмотр настроек.
type HomeAssistantService struct {
	db     *pgxpool.Pool
	client *http.Client
}

// homeAssistantSettingsKey — ключ в server_settings.
const homeAssistantSettingsKey = "home_assistant"

// Домены сущностей, которые имеет смысл предлагать в сценарии: реле и
// свет (включить), ворота и ставни (открыть), кнопки (нажать), сценарии
// и скрипты (запустить). Датчики в список не попадают — их не «нажимают».
var homeAssistantDomains = map[string]bool{
	"switch":        true,
	"light":         true,
	"cover":         true,
	"button":        true,
	"script":        true,
	"scene":         true,
	"input_boolean": true,
}

// HomeAssistantSettings — адрес и токен Home Assistant.
//
// Token наружу не отдаётся: он нужен только службе, интерфейс узнаёт
// лишь признак HasToken, чтобы не показывать пустое поле как «не задано».
type HomeAssistantSettings struct {
	URL      string `json:"url"`
	Token    string `json:"token,omitempty"`
	HasToken bool   `json:"has_token"`
}

// HAEntity — сущность Home Assistant для выбора в сценарии.
type HAEntity struct {
	EntityID string `json:"entity_id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Domain   string `json:"domain"`
}

// NewHomeAssistantService создаёт службу.
func NewHomeAssistantService(db *pgxpool.Pool) *HomeAssistantService {
	return &HomeAssistantService{
		db: db,
		// Таймаут небольшой: сценарий не должен ждать HA дольше, чем
		// человек ждёт открытия ворот.
		client: &http.Client{Timeout: 6 * time.Second},
	}
}

// Settings читает сохранённые адрес и токен (токен — в поле Token, наружу
// его отдаёт только внутренний вызов).
func (s *HomeAssistantService) Settings(ctx context.Context) (HomeAssistantSettings, error) {
	if s == nil || s.db == nil {
		return HomeAssistantSettings{}, nil
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`SELECT value FROM server_settings WHERE key = $1`, homeAssistantSettingsKey,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return HomeAssistantSettings{}, nil
	}
	if err != nil {
		return HomeAssistantSettings{}, err
	}
	var out HomeAssistantSettings
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return HomeAssistantSettings{}, fmt.Errorf("разбор настроек Home Assistant: %w", err)
		}
	}
	out.URL = strings.TrimRight(strings.TrimSpace(out.URL), "/")
	out.HasToken = strings.TrimSpace(out.Token) != ""
	return out, nil
}

// SaveSettings сохраняет адрес и токен.
//
// Пустой токен означает «не менять»: интерфейс не отдаёт сохранённый
// токен обратно, и сохранение формы без правки этого поля не должно его
// стирать. То же для адреса — пустой оставляем прежним, иначе случайная
// очистка поля молча ломала бы все сценарии.
func (s *HomeAssistantService) SaveSettings(ctx context.Context, in HomeAssistantSettings) (HomeAssistantSettings, error) {
	cur, err := s.Settings(ctx)
	if err != nil {
		return HomeAssistantSettings{}, err
	}
	out := cur
	if u := strings.TrimRight(strings.TrimSpace(in.URL), "/"); u != "" {
		out.URL = u
	}
	if t := strings.TrimSpace(in.Token); t != "" {
		out.Token = t
	}
	if out.URL != "" && !strings.HasPrefix(out.URL, "http://") && !strings.HasPrefix(out.URL, "https://") {
		return HomeAssistantSettings{}, fmt.Errorf("адрес Home Assistant должен начинаться с http:// или https://")
	}

	raw, err := json.Marshal(map[string]string{"url": out.URL, "token": out.Token})
	if err != nil {
		return HomeAssistantSettings{}, err
	}
	if _, err := s.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = $2::jsonb, updated_at = now()`,
		homeAssistantSettingsKey, string(raw)); err != nil {
		return HomeAssistantSettings{}, err
	}
	out.HasToken = out.Token != ""
	return out, nil
}

// Ping проверяет связь с Home Assistant и возвращает число сущностей.
//
// Адрес и токен можно передать в аргументах: оператор должен уметь
// проверить только что введённые значения до сохранения и не записывать
// в базу заведомо нерабочие.
func (s *HomeAssistantService) Ping(ctx context.Context, override HomeAssistantSettings) (int, error) {
	cfg, err := s.merged(ctx, override)
	if err != nil {
		return 0, err
	}
	states, err := s.states(ctx, cfg)
	if err != nil {
		return 0, err
	}
	return len(states), nil
}

// Entities отдаёт сущности, которые можно выбрать в сценарии.
func (s *HomeAssistantService) Entities(ctx context.Context) ([]HAEntity, error) {
	cfg, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	states, err := s.states(ctx, cfg)
	if err != nil {
		return nil, err
	}
	out := make([]HAEntity, 0, len(states))
	for _, st := range states {
		domain := st.domain()
		if !homeAssistantDomains[domain] {
			continue
		}
		name, _ := st.Attributes["friendly_name"].(string)
		if name == "" {
			name = strings.TrimPrefix(st.EntityID, domain+".")
		}
		out = append(out, HAEntity{
			EntityID: st.EntityID,
			Name:     name,
			State:    st.State,
			Domain:   domain,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CallService вызывает действие Home Assistant для сущности.
//
// action — что сделать: turn_on / turn_off / toggle / open / close / stop /
// press / run. Имя службы зависит от домена сущности: у ворот (cover)
// включение — это open_cover, у кнопки (button) — press, у сценария
// (scene) — turn_on. Наружу эта разница не выходит: оператор выбирает
// «Открыть» или «Нажать».
func (s *HomeAssistantService) CallService(ctx context.Context, entityID, action string) error {
	cfg, err := s.Settings(ctx)
	if err != nil {
		return err
	}
	if cfg.URL == "" || cfg.Token == "" {
		return fmt.Errorf("Home Assistant не настроен: укажите адрес и токен в настройках")
	}
	domain, service, err := homeAssistantServiceFor(entityID, action)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{
		"entity_id": entityID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.URL+"/api/services/"+domain+"/"+service, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("Home Assistant недоступен: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Home Assistant ответил кодом %d на %s.%s (%s)",
			resp.StatusCode, domain, service, entityID)
	}
	return nil
}

// merged подставляет переданные значения поверх сохранённых.
func (s *HomeAssistantService) merged(ctx context.Context, override HomeAssistantSettings) (HomeAssistantSettings, error) {
	cfg, err := s.Settings(ctx)
	if err != nil {
		return HomeAssistantSettings{}, err
	}
	if u := strings.TrimRight(strings.TrimSpace(override.URL), "/"); u != "" {
		cfg.URL = u
	}
	if t := strings.TrimSpace(override.Token); t != "" {
		cfg.Token = t
	}
	return cfg, nil
}

// haState — сырой ответ /api/states: имя, состояние, атрибуты.
type haState struct {
	EntityID   string                 `json:"entity_id"`
	State      string                 `json:"state"`
	Attributes map[string]interface{} `json:"attributes"`
}

func (st haState) domain() string {
	if i := strings.IndexByte(st.EntityID, '.'); i > 0 {
		return st.EntityID[:i]
	}
	return ""
}

// states запрашивает список сущностей у Home Assistant.
func (s *HomeAssistantService) states(ctx context.Context, cfg HomeAssistantSettings) ([]haState, error) {
	if cfg.URL == "" || cfg.Token == "" {
		return nil, fmt.Errorf("Home Assistant не настроен: укажите адрес и токен")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.URL+"/api/states", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Home Assistant недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("Home Assistant отклонил токен (401): проверьте долгосрочный токен доступа")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Home Assistant ответил кодом %d", resp.StatusCode)
	}
	var out []haState
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("ответ Home Assistant не разобран: %w", err)
	}
	return out, nil
}

// homeAssistantServiceFor переводит «что сделать» в вызов службы HA.
//
// Отдельная функция, а не switch внутри CallService: пары «домен + действие»
// проверяются тестом, а ошибка здесь — это молча не открывшиеся ворота.
func homeAssistantServiceFor(entityID, action string) (domain, service string, err error) {
	entityID = strings.TrimSpace(entityID)
	i := strings.IndexByte(entityID, '.')
	if i <= 0 || i == len(entityID)-1 {
		return "", "", fmt.Errorf("некорректный entity_id: %q", entityID)
	}
	domain = entityID[:i]
	act := strings.ToLower(strings.TrimSpace(action))
	if act == "" {
		// Пустое действие — «включить»: для реле это и есть открытие.
		act = "turn_on"
	}
	switch domain {
	case "cover":
		switch act {
		case "open", "turn_on":
			return domain, "open_cover", nil
		case "close", "turn_off":
			return domain, "close_cover", nil
		case "stop":
			return domain, "stop_cover", nil
		case "toggle":
			return domain, "toggle", nil
		default:
			return "", "", fmt.Errorf("действие %q не подходит для %s", action, domain)
		}
	case "button":
		if act == "press" || act == "turn_on" {
			return domain, "press", nil
		}
		return "", "", fmt.Errorf("для кнопки доступно только «нажать»")
	case "script", "scene":
		if act == "run" || act == "turn_on" {
			return domain, "turn_on", nil
		}
		return "", "", fmt.Errorf("для %s доступен только запуск", domain)
	case "switch", "light", "input_boolean":
		switch act {
		case "turn_on", "turn_off", "toggle":
			return domain, act, nil
		}
		return "", "", fmt.Errorf("действие %q не подходит для %s", action, domain)
	}
	return "", "", fmt.Errorf("тип сущности %q не поддерживается сценарием", domain)
}
