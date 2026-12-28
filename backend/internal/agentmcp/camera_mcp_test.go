package agentmcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

// mcpCallStub — подмена вызова инструмента камеры: проверяем инструменты
// агента без сети и без камеры.
type mcpCallStub struct {
	calls int
	tool  string
	args  map[string]any
	res   *service.CameraMCPResult
	err   error
}

func (s *mcpCallStub) Call(_ context.Context, _ *domain.Camera, tool string, args map[string]any) (*service.CameraMCPResult, error) {
	s.calls++
	s.tool = tool
	s.args = args
	return s.res, s.err
}

func TestCameraSeeRequiresCamerasView(t *testing.T) {
	stub := &mcpCallStub{res: &service.CameraMCPResult{Text: "{}"}}
	o := Options{
		Cameras:   camStub{{ID: uuid.New(), Name: "на гараже"}},
		CameraMCP: stub,
	}
	ctx := withUser(context.Background(), viewerUser())
	if _, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{Camera: "на гараже"}); err == nil {
		t.Fatal("ожидалась ошибка прав")
	}
	if stub.calls != 0 {
		t.Fatal("без права камеру смотреть нельзя")
	}
}

func TestCameraSeeReturnsTextAndImage(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	img := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	stub := &mcpCallStub{res: &service.CameraMCPResult{
		Text:  `{"view":0,"objects":[]}`,
		Image: img,
		MIME:  "image/jpeg",
	}}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}
	ctx := withUser(context.Background(), adminUser())

	res, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{Camera: "на гараже"})
	if err != nil {
		t.Fatalf("camera_see не сработал: %v", err)
	}
	if res == nil || len(res.Content) != 2 {
		t.Fatalf("ожидались текст и картинка, получено: %#v", res)
	}
	if _, ok := res.Content[0].(*mcp.TextContent); !ok {
		t.Errorf("первым должен идти текст, а не %T", res.Content[0])
	}
	image, ok := res.Content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("вторым должна идти картинка, а не %T", res.Content[1])
	}
	if string(image.Data) != string(img) || image.MIMEType != "image/jpeg" {
		t.Errorf("картинка искажена: %d байт, %s", len(image.Data), image.MIMEType)
	}
	if stub.tool != service.CameraMCPToolSee {
		t.Errorf("вызван инструмент камеры %q", stub.tool)
	}
}

func TestCameraSeeForwardsRegion(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	stub := &mcpCallStub{res: &service.CameraMCPResult{Text: `{"view":0}`, Image: []byte{1, 2, 3}}}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}
	ctx := withUser(context.Background(), adminUser())

	region := []float64{0.25, 0.45, 0.3, 0.3}
	if _, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{
		Camera: "на гараже", Width: 640, Region: region,
	}); err != nil {
		t.Fatalf("camera_see с region не сработал: %v", err)
	}
	if stub.args["width"] != 640 {
		t.Errorf("width не передан камере: %#v", stub.args)
	}
	got, ok := stub.args["region"].([]float64)
	if !ok || len(got) != 4 || got[0] != 0.25 {
		t.Errorf("region не передан камере: %#v", stub.args)
	}

	if _, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{
		Camera: "на гараже", Region: []float64{0.1, 0.2},
	}); err == nil {
		t.Error("region не из четырёх чисел должен отвергаться")
	}
}

// Поворот камеры — действие, а не просмотр: у наблюдателя с правом только на
// камеры поворот запрещён.
func TestCameraLookNeedsPTZPermission(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	stub := &mcpCallStub{res: &service.CameraMCPResult{Text: `{}`}}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}

	ctx := withUser(context.Background(), viewerUser(domain.PermCamerasView))
	if _, _, err := o.cameraLook(ctx, &mcp.CallToolRequest{}, cameraLookIn{
		Camera: "на гараже", Direction: "left",
	}); err == nil {
		t.Fatal("без права ptz.control поворот запрещён")
	}
	if stub.calls != 0 {
		t.Fatal("камера не должна была получить команду поворота")
	}

	if _, _, err := o.cameraLook(ctx, &mcp.CallToolRequest{}, cameraLookIn{
		Camera: "на гараже", Direction: "вбок",
	}); err == nil {
		t.Error("неизвестное направление должно отвергаться до вызова камеры")
	}
}

func TestCameraStatusReturnsStructured(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	stub := &mcpCallStub{res: &service.CameraMCPResult{
		Text: `{"head":{"can_turn":false},"object_detection":{"state":"started"}}`,
	}}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}
	ctx := withUser(context.Background(), adminUser())

	res, out, err := o.cameraStatus(ctx, &mcp.CallToolRequest{}, cameraStatusIn{Camera: "на гараже"})
	if err != nil {
		t.Fatalf("camera_status не сработал: %v", err)
	}
	if res != nil {
		t.Errorf("для текстового ответа без картинки структура должна идти через jsonResult")
	}
	m, _ := out.(map[string]any)
	if _, ok := m["head"]; !ok {
		t.Errorf("ответ камеры не разобран как JSON: %#v", out)
	}
}

// Отказ инструмента камера присылает как isError и {"error":"…"} — агенту
// нужно объяснение («камера не умеет поворачивать»), а не пустой сбой.
func TestCameraToolSurfacesRefusalText(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	stub := &mcpCallStub{res: &service.CameraMCPResult{
		Text:    `{"error":"This camera cannot turn; status says why"}`,
		IsError: true,
	}}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}
	ctx := withUser(context.Background(), adminUser())

	_, _, err := o.cameraLook(ctx, &mcp.CallToolRequest{}, cameraLookIn{Camera: "на гараже", Direction: "left"})
	if err == nil || !strings.Contains(err.Error(), "cannot turn") {
		t.Fatalf("ожидался текст отказа камеры, получено: %v", err)
	}
}

func TestCameraSeeNeedsConfiguredMCP(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	o := Options{Cameras: camStub{cam}} // CameraMCP не задан
	ctx := withUser(context.Background(), adminUser())
	_, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{Camera: "на гараже"})
	if err == nil || !strings.Contains(err.Error(), "не настроен") {
		t.Fatalf("без настроенного MCP нужна понятная ошибка, получено: %v", err)
	}
}

func TestCameraSeePropagatesCallerError(t *testing.T) {
	cam := domain.Camera{ID: uuid.New(), Name: "на гараже"}
	stub := &mcpCallStub{err: errors.New("MCP на камере «на гараже» не включён")}
	o := Options{Cameras: camStub{cam}, CameraMCP: stub}
	ctx := withUser(context.Background(), adminUser())
	_, _, err := o.cameraSee(ctx, &mcp.CallToolRequest{}, cameraSeeIn{Camera: "на гараже"})
	if err == nil || !strings.Contains(err.Error(), "не включён") {
		t.Fatalf("ошибка сервиса должна дойти до агента, получено: %v", err)
	}
}
