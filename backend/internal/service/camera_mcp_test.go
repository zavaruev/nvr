package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("не удалось собрать JPEG: %v", err)
	}
	return buf.Bytes()
}

func jpegWidth(t *testing.T, raw []byte) int {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("картинка не разобрана: %v", err)
	}
	return cfg.Width
}

// cameraMCPStub — поддельная камера: держит состояние MCP и отвечает на
// /mcp как настоящий majestic.
type cameraMCPStub struct {
	mu       sync.Mutex
	enabled  bool
	token    string
	revoked  bool
	lastTool string
	lastArgs map[string]any
	lastAuth string
	image    []byte
	tools    string
}

func (s *cameraMCPStub) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/config.json", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		en := s.enabled
		s.mu.Unlock()
		_, _ = io.WriteString(w, `{"mcp":{"enabled":`+boolStr(en)+`}}`)
	})
	mux.HandleFunc("/api/v1/config", func(w http.ResponseWriter, r *http.Request) {
		var patch struct {
			MCP struct {
				Enabled *bool `json:"enabled"`
			} `json:"mcp"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			t.Errorf("камера получила не JSON: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if patch.MCP.Enabled != nil {
			s.mu.Lock()
			s.enabled = *patch.MCP.Enabled
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/v1/mcp/token", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			s.mu.Lock()
			s.token = "mjmcp_testtoken"
			s.revoked = false
			s.mu.Unlock()
			_, _ = io.WriteString(w, `{"token":"mjmcp_testtoken","exists":true,"enabled":true}`)
		case http.MethodDelete:
			s.mu.Lock()
			s.token = ""
			s.revoked = true
			s.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		want := "Bearer " + s.token
		s.lastAuth = r.Header.Get("Authorization")
		en := s.enabled
		s.mu.Unlock()
		if !en || s.lastAuth != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("/mcp получил не JSON: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			if s.tools == "" {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"see","description":"Look"},{"name":"status","description":"Status"}]}}`)
				return
			}
			_, _ = io.WriteString(w, s.tools)
		case "tools/call":
			s.mu.Lock()
			s.lastTool = req.Params.Name
			s.lastArgs = req.Params.Arguments
			img := s.image
			s.mu.Unlock()
			if req.Params.Name == "look" {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"error\":\"This camera cannot turn; status says why\"}"}],"isError":true}}`)
				return
			}
			if len(img) == 0 {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"head\":{\"can_turn\":false}}"}],"isError":false}}`)
				return
			}
			payload := map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": `{"view":0,"objects":[]}`},
						{"type": "image", "data": base64.StdEncoding.EncodeToString(img), "mimeType": "image/jpeg"},
					},
					"isError": false,
				},
			}
			_ = json.NewEncoder(w).Encode(payload)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	return mux
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func cameraWithMCPToken(ip, token string) *domain.Camera {
	return &domain.Camera{
		ID:   uuid.New(),
		Name: "на гараже",
		IP:   ip,
		Settings: map[string]any{
			"username":          "root",
			"password":          "secret",
			domain.CameraMCPKey: token,
		},
	}
}

func TestCameraMCPCallParsesTextAndImage(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	img := testJPEG(t, 640, 360)
	stub.image = img
	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	res, err := svc.Call(context.Background(), cam, CameraMCPToolSee, map[string]any{"width": 640})
	if err != nil {
		t.Fatalf("вызов see не удался: %v", err)
	}
	if res.IsError {
		t.Fatalf("камера отметила ошибку: %s", res.Text)
	}
	if res.Text != `{"view":0,"objects":[]}` {
		t.Errorf("текст ответа не передан: %q", res.Text)
	}
	if !bytes.Equal(res.Image, img) {
		t.Errorf("картинка не передана (получено %d байт, ждали %d)", len(res.Image), len(img))
	}
	if res.MIME != "image/jpeg" {
		t.Errorf("MIME картинки = %q", res.MIME)
	}
	if stub.lastTool != CameraMCPToolSee {
		t.Errorf("на камере вызван инструмент %q", stub.lastTool)
	}
	if stub.lastAuth != "Bearer mjmcp_testtoken" {
		t.Errorf("токен не передан: %q", stub.lastAuth)
	}
}

// Камера на SSC338Q без region отдаёт 4K и width не соблюдает, поэтому ширину
// кадра соблюдает сервер: иначе каждый «посмотри» гнал бы полтора мегабайта.
func TestCameraMCPCallDownscalesImageToRequestedWidth(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	stub.image = testJPEG(t, 800, 450)
	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	res, err := svc.Call(context.Background(), cam, CameraMCPToolSee, map[string]any{"width": float64(320)})
	if err != nil {
		t.Fatalf("вызов see не удался: %v", err)
	}
	if w := jpegWidth(t, res.Image); w != 320 {
		t.Errorf("ширина картинки = %d, ждали 320", w)
	}
}

// Без width и без region кадр уменьшается до ширины по умолчанию: контракт
// камеры обещает see с 640, а на SSC338Q без region приходит 4K.
func TestCameraMCPCallUsesDefaultWidthWithoutRegion(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	stub.image = testJPEG(t, 800, 450)
	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	res, err := svc.Call(context.Background(), cam, CameraMCPToolSee, map[string]any{})
	if err != nil {
		t.Fatalf("вызов see не удался: %v", err)
	}
	if w := jpegWidth(t, res.Image); w != 640 {
		t.Errorf("ширина картинки = %d, ждали 640 по умолчанию", w)
	}
}

// Кадр с region — крупный план в родном разрешении; его не уменьшаем, пока
// ширину не попросили явно.
func TestCameraMCPCallKeepsNativeCropWithoutWidth(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	stub.image = testJPEG(t, 1152, 652)
	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	res, err := svc.Call(context.Background(), cam, CameraMCPToolSee,
		map[string]any{"region": []float64{0.25, 0.45, 0.3, 0.3}})
	if err != nil {
		t.Fatalf("вызов see с region не удался: %v", err)
	}
	if w := jpegWidth(t, res.Image); w != 1152 {
		t.Errorf("ширина кропа = %d, ждали 1152 (родное разрешение)", w)
	}
}

func TestCameraMCPCallSurfacesToolRefusal(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	res, err := svc.Call(context.Background(), cam, CameraMCPToolLook, map[string]any{"direction": "left"})
	if err != nil {
		t.Fatalf("отказ инструмента не должен быть ошибкой связи: %v", err)
	}
	if !res.IsError {
		t.Fatalf("ожидалась пометка isError")
	}
	if !strings.Contains(res.Text, "cannot turn") {
		t.Errorf("текст отказа не передан: %q", res.Text)
	}
}

func TestCameraMCPCallWithoutTokenExplains(t *testing.T) {
	svc := &CameraMCPService{}
	cam := cameraWithMCPToken("127.0.0.1:1", "")
	if _, err := svc.Call(context.Background(), cam, CameraMCPToolSee, nil); err == nil ||
		!strings.Contains(err.Error(), "не включён") {
		t.Fatalf("без токена нужна ошибка про выключенный MCP, получено: %v", err)
	}
}

func TestCameraMCPCallUnauthorizedPointsToToken(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_other"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_stale")

	_, err := svc.Call(context.Background(), cam, CameraMCPToolStatus, nil)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("при 401 нужна ошибка про токен, получено: %v", err)
	}
}

func TestCameraMCPListTools(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	svc := &CameraMCPService{client: srv.Client()}
	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")

	tools, err := svc.ListTools(context.Background(), cam)
	if err != nil {
		t.Fatalf("tools/list не удался: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "see" || tools[1].Name != "status" {
		t.Fatalf("разобран не тот список инструментов: %+v", tools)
	}
}

// extractJSONRPC: камера отвечает обычным JSON, но по контракту MCP сервер
// вправе прислать поток событий — разбирать оба варианта.
func TestExtractJSONRPCFromSSE(t *testing.T) {
	body := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"
	if got := string(extractJSONRPC([]byte(body))); got != `{"jsonrpc":"2.0","id":1,"result":{}}` {
		t.Errorf("из SSE извлечено %q", got)
	}
	plain := []byte(` {"jsonrpc":"2.0","id":1} `)
	if got := string(extractJSONRPC(plain)); got != `{"jsonrpc":"2.0","id":1}` {
		t.Errorf("обычный JSON искажён: %q", got)
	}
}

// --- состояние и включение ---

type cameraMCPRepoStub struct {
	cam   *domain.Camera
	key   string
	value any
}

func (r *cameraMCPRepoStub) GetByID(_ context.Context, _ uuid.UUID) (*domain.Camera, error) {
	return r.cam, nil
}

func (r *cameraMCPRepoStub) UpdateSettingsKey(_ context.Context, _ uuid.UUID, key string, value any) error {
	r.key = key
	r.value = value
	if r.cam.Settings == nil {
		r.cam.Settings = map[string]any{}
	}
	if value == "" {
		delete(r.cam.Settings, key)
	} else {
		r.cam.Settings[key] = value
	}
	return nil
}

func TestCameraMCPEnableMintsAndSavesToken(t *testing.T) {
	stub := &cameraMCPStub{}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "")
	repo := &cameraMCPRepoStub{cam: cam}
	svc := &CameraMCPService{repo: repo, client: srv.Client()}

	st, err := svc.Enable(context.Background(), cam.ID)
	if err != nil {
		t.Fatalf("включение MCP не удалось: %v", err)
	}
	if !st.Enabled || !st.HasToken || !st.TokenValid {
		t.Errorf("состояние после включения: %+v", st)
	}
	if len(st.Tools) == 0 {
		t.Errorf("после включения должны быть видны инструменты камеры")
	}
	if repo.key != domain.CameraMCPKey || repo.value != "mjmcp_testtoken" {
		t.Errorf("токен не сохранён: ключ %q, значение %v", repo.key, repo.value)
	}
	if st.URL == "" || !strings.HasSuffix(st.URL, "/mcp") {
		t.Errorf("адрес MCP камеры не заполнен: %q", st.URL)
	}
}

func TestCameraMCPDisableRevokesToken(t *testing.T) {
	stub := &cameraMCPStub{enabled: true, token: "mjmcp_testtoken"}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "mjmcp_testtoken")
	repo := &cameraMCPRepoStub{cam: cam}
	svc := &CameraMCPService{repo: repo, client: srv.Client()}

	st, err := svc.Disable(context.Background(), cam.ID)
	if err != nil {
		t.Fatalf("выключение MCP не удалось: %v", err)
	}
	if !stub.revoked {
		t.Errorf("токен на камере не отозван")
	}
	if st.Enabled || st.HasToken {
		t.Errorf("состояние после выключения: %+v", st)
	}
	if _, ok := cam.Settings[domain.CameraMCPKey]; ok {
		t.Errorf("токен остался в настройках камеры")
	}
}

// Старый образ без раздела mcp: не ошибка, а «не поддерживается» — в состоянии,
// и понятный отказ при включении.
func TestCameraMCPStateUnsupportedFirmware(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/config.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"system":{}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cam := cameraWithMCPToken(strings.TrimPrefix(srv.URL, "http://"), "")
	repo := &cameraMCPRepoStub{cam: cam}
	svc := &CameraMCPService{repo: repo, client: srv.Client()}

	st, err := svc.State(context.Background(), cam.ID)
	if err != nil {
		t.Fatalf("состояние не прочитано: %v", err)
	}
	if st.Supported {
		t.Errorf("прошивка без раздела mcp не должна считаться поддерживающей")
	}
	if _, err := svc.Enable(context.Background(), cam.ID); err == nil ||
		!strings.Contains(err.Error(), "не поддерживает") {
		t.Fatalf("включение на старой прошивке должно отказывать понятно, получено: %v", err)
	}
}
