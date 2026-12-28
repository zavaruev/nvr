package telegrambot

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/notify"
	"github.com/nvr/backend/internal/service"
)

// fakeCameraMCP запоминает вызов и отдаёт заранее заданный ответ камеры.
type fakeCameraMCP struct {
	cameraID uuid.UUID
	tool     string
	args     map[string]any
	res      *service.CameraMCPResult
	err      error
	calls    int
}

func (f *fakeCameraMCP) CallByID(_ context.Context, cameraID uuid.UUID, tool string, args map[string]any) (*service.CameraMCPResult, error) {
	f.calls++
	f.cameraID = cameraID
	f.tool = tool
	f.args = args
	return f.res, f.err
}

// fakeCaptioner описывает кадр заранее заданной фразой.
type fakeCaptioner struct {
	text string
	err  error
	saw  int
}

func (f *fakeCaptioner) CaptionImage(context.Context, []byte, string) (string, error) {
	f.saw++
	return f.text, f.err
}

// TestParseLookIntent проверяет границу между «посмотри сейчас» и архивом.
// Ошибка здесь стоит дорого в обе стороны: «посмотри, что было вчера»
// получило бы кадр за сейчас вместо вчерашних событий, а «что сейчас на
// гараже» ушло бы в архив и вернуло последнюю запись.
func TestParseLookIntent(t *testing.T) {
	cases := []struct {
		question string
		tool     string
		hint     bool
		ok       bool
	}{
		{"посмотри, что сейчас на гараже", service.CameraMCPToolSee, false, true},
		{"что сейчас на камере", service.CameraMCPToolSee, false, true},
		{"кто там во дворе", service.CameraMCPToolSee, false, true},
		{"поверни камеру налево", service.CameraMCPToolLook, false, true},
		{"поверни камеру", "", true, true},
		{"следи за машиной 5 минут", service.CameraMCPToolFollow, false, true},
		{"следи за", "", true, true},
		{"останови камеру", service.CameraMCPToolStop, false, true},
		{"камера поворачивается?", service.CameraMCPToolStatus, false, true},
		// Прошлое и медиа — не «сейчас».
		{"посмотри, что было у калитки за час", "", false, false},
		{"покажи последнюю запись", "", false, false},
		{"что было вчера ночью", "", false, false},
		{"сколько машин проехало сегодня", "", false, false},
		{"что происходит", "", false, false},
	}

	for _, c := range cases {
		intent, ok := parseLookIntent(c.question)
		if ok != c.ok {
			t.Errorf("%q: ok=%v, ожидалось %v", c.question, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if intent.Tool != c.tool {
			t.Errorf("%q: инструмент %q, ожидался %q", c.question, intent.Tool, c.tool)
		}
		if (intent.Hint != "") != c.hint {
			t.Errorf("%q: подсказка %q, ожидалась (есть=%v)", c.question, intent.Hint, c.hint)
		}
	}
}

// TestParseLookIntentDirection проверяет, что направление берётся из фразы,
// а не из любого «лево» в вопросе.
func TestParseLookIntentDirection(t *testing.T) {
	intent, ok := parseLookIntent("поверни камеру вверх")
	if !ok || intent.Tool != service.CameraMCPToolLook {
		t.Fatalf("поворот вверх не распознан: %+v ok=%v", intent, ok)
	}
	if dir, _ := intent.Args["direction"].(string); dir != "up" {
		t.Errorf("направление %v, ожидалось up", intent.Args["direction"])
	}

	intent, ok = parseLookIntent("следи за собакой 3 минуты")
	if !ok || intent.Tool != service.CameraMCPToolFollow {
		t.Fatalf("слежение не распознано: %+v ok=%v", intent, ok)
	}
	if what, _ := intent.Args["what"].(string); what != "animal" {
		t.Errorf("цель слежения %v, ожидалась animal", intent.Args["what"])
	}
	if mins, _ := intent.Args["minutes"].(float64); mins != 3 {
		t.Errorf("минуты %v, ожидалось 3", intent.Args["minutes"])
	}
}

// TestLookScopedReturnsFrameWithCaption — основной путь в приложении:
// «посмотри, что сейчас на гараже» отдаёт кадр и его описание, а кадр
// приходит в base64 (второй запрос за файлом показал бы уже другой кадр).
func TestLookScopedReturnsFrameWithCaption(t *testing.T) {
	camID := uuid.New()
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{
		Image: jpeg, MIME: "image/jpeg", Text: `{"view":0}`,
	}}
	capr := &fakeCaptioner{text: "Пустой двор, снег."}

	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: camID, Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithMedia(nil, capr, "model").WithCameraMCP(mcp)

	answer := bot.answerForClientScoped(context.Background(),
		"посмотри, что сейчас на гараже", "", "", uuid.Nil, nil)

	if mcp.calls != 1 {
		t.Fatalf("камеру спросили %d раз, ожидался один", mcp.calls)
	}
	if mcp.tool != service.CameraMCPToolSee {
		t.Errorf("вызван инструмент %q, ожидался see", mcp.tool)
	}
	if mcp.cameraID != camID {
		t.Errorf("вызвана камера %v, ожидалась %v", mcp.cameraID, camID)
	}
	if w, _ := mcp.args["width"].(int); w != lookWidth {
		t.Errorf("ширина %v, ожидалась %d", mcp.args["width"], lookWidth)
	}
	if capr.saw != 1 {
		t.Errorf("кадр описан %d раз, ожидался один", capr.saw)
	}
	if answer.Media == nil || answer.Media.Kind != "photo" {
		t.Fatalf("ожидался кадр, получено %+v", answer.Media)
	}
	if answer.Media.ImageBase64 != base64.StdEncoding.EncodeToString(jpeg) {
		t.Errorf("кадр в ответе не совпал с полученным с камеры")
	}
	if !strings.Contains(answer.Media.Caption, "Гараж") ||
		!strings.Contains(answer.Media.Caption, "Пустой двор") {
		t.Errorf("подпись без камеры или описания: %q", answer.Media.Caption)
	}
	if strings.Contains(answer.Text, "<b>") {
		t.Errorf("в приложении не должно быть HTML-разметки: %q", answer.Text)
	}
}

// TestLookScopedUsesCameraScope — в карточке камеры её не называют словами.
func TestLookScopedUsesCameraScope(t *testing.T) {
	camID := uuid.New()
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{
		Image: []byte{0xFF, 0xD8}, MIME: "image/jpeg",
	}}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: camID, Name: "Гараж", Enabled: true},
		{ID: uuid.New(), Name: "Курятник", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "что сейчас", camID, nil)
	if !result.Handled || result.Payload == nil {
		t.Fatalf("кадр не снят: %+v", result)
	}
	if mcp.cameraID != camID {
		t.Errorf("вызвана камера %v, ожидалась камера из карточки %v", mcp.cameraID, camID)
	}
	// Без зрячей модели подпись остаётся с камерой и временем.
	if !strings.Contains(result.Payload.Caption, "Гараж") {
		t.Errorf("в подписи нет камеры: %q", result.Payload.Caption)
	}
}

// TestLookScopedStatusExplainsHead — «камера поворачивается?» отвечает
// словами, а не JSON камеры: именно из-за головы этот вопрос и задают.
func TestLookScopedStatusExplainsHead(t *testing.T) {
	camID := uuid.New()
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{Text: `{
		"head":{"can_turn":false,"why":"the motor is switched off in the settings (ptz.enabled)"},
		"object_detection":{"state":"started","can_recognise":["human","vehicle"]},
		"follow":{"state":"off"}}`}}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: camID, Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	// Камеру в чате называют словами: без имени помощник не угадывает,
	// о какой из камер речь.
	result := bot.lookScoped(context.Background(), "гараж поворачивается?", uuid.Nil, nil)
	if !result.Handled || result.Payload != nil {
		t.Fatalf("ожидался текстовый ответ: %+v", result)
	}
	if mcp.tool != service.CameraMCPToolStatus {
		t.Errorf("вызван инструмент %q, ожидался status", mcp.tool)
	}
	for _, want := range []string{"не поворачивается", "ptz.enabled", "слежение: выключено", "детекция"} {
		if !strings.Contains(result.Message, want) {
			t.Errorf("в ответе нет %q: %q", want, result.Message)
		}
	}
}

// TestLookScopedToolRefusal — камера без головы отказывает объяснением, и
// человеку показывается именно причина, а не «ошибка 500».
func TestLookScopedToolRefusal(t *testing.T) {
	camID := uuid.New()
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{
		IsError: true,
		Text:    `{"error":"This camera cannot turn; status says why"}`,
	}}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: camID, Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "поверни налево камеру гараж", uuid.Nil, nil)
	if !result.Handled || result.Payload != nil {
		t.Fatalf("ожидался текстовый отказ: %+v", result)
	}
	if !strings.Contains(result.Message, "cannot turn") {
		t.Errorf("в отказе нет объяснения камеры: %q", result.Message)
	}
}

// TestLookScopedMCPNotEnabled — понятная причина вместо молчания: на камере
// без включённого MCP человек должен узнать, где его включить.
func TestLookScopedMCPNotEnabled(t *testing.T) {
	camID := uuid.New()
	mcp := &fakeCameraMCP{err: errors.New("MCP на камере «Гараж» не включён: включите его в карточке камеры")}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: camID, Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "посмотри, что сейчас на гараже", uuid.Nil, nil)
	if !result.Handled {
		t.Fatal("просьба должна быть обработана")
	}
	if !strings.Contains(result.Message, "не включён") {
		t.Errorf("нет причины отказа: %q", result.Message)
	}
}

// TestLookScopedWithoutCameraHints — камеру не назвали: подсказка со
// списком, а не выдуманная камера.
func TestLookScopedWithoutCameraHints(t *testing.T) {
	mcp := &fakeCameraMCP{}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "посмотри, что сейчас", uuid.Nil, nil)
	if !result.Handled || !strings.Contains(result.Message, "Не понял, с какой камеры") {
		t.Fatalf("ожидалась подсказка со списком камер: %+v", result)
	}
	if mcp.calls != 0 {
		t.Errorf("камеру не должны были спрашивать: вызовов %d", mcp.calls)
	}
}

// TestLookScopedLeavesSystemQuestionToSummary — «что сейчас происходит» без
// камеры это вопрос про систему: на него отвечает сводка, а не подсказка
// про камеры.
func TestLookScopedLeavesSystemQuestionToSummary(t *testing.T) {
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(&fakeCameraMCP{})

	if result := bot.lookScoped(context.Background(), "что сейчас происходит", uuid.Nil, nil); result.Handled {
		t.Errorf("вопрос про систему взят на себя: %+v", result)
	}
}

// TestLookScopedDisabledCamera — выключенную камеру не спрашиваем.
func TestLookScopedDisabledCamera(t *testing.T) {
	mcp := &fakeCameraMCP{}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Гараж", Enabled: false},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "посмотри, что сейчас на гараже", uuid.Nil, nil)
	if !result.Handled || !strings.Contains(result.Message, "выключена") {
		t.Fatalf("ожидался отказ про выключенную камеру: %+v", result)
	}
	if mcp.calls != 0 {
		t.Errorf("выключенную камеру спрашивать не должны: вызовов %d", mcp.calls)
	}
}

// TestLookScopedWithoutMCP — установка без камерного MCP работает как
// раньше: просьба уходит обычному пути, а не отвечает ошибкой.
func TestLookScopedWithoutMCP(t *testing.T) {
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Гараж", Enabled: true},
	}}, nil, nil, nil)

	if result := bot.lookScoped(context.Background(), "посмотри, что сейчас на гараже", uuid.Nil, nil); result.Handled {
		t.Errorf("без MCP просьба не должна обрабатываться: %+v", result)
	}
}

// TestLookScopedHidesForeignCamera — в приложении камеру, названную в
// вопросе, выбираем только среди видимых: живой кадр приходит в ответе, и
// проверить право потом некому.
func TestLookScopedHidesForeignCamera(t *testing.T) {
	visible := uuid.New()
	hidden := uuid.New()
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{Image: []byte{0xFF, 0xD8}}}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: visible, Name: "Гараж", Enabled: true},
		{ID: hidden, Name: "Кухня", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "посмотри, что сейчас на кухне", uuid.Nil,
		&CameraVisible{IDs: []uuid.UUID{visible}})
	if result.Payload != nil || mcp.calls != 0 {
		t.Fatalf("кадр чужой камеры показан: %+v, вызовов %d", result, mcp.calls)
	}
	if strings.Contains(result.Message, "Кухня") {
		t.Errorf("в подсказке мелькнула чужая камера: %q", result.Message)
	}
}

// TestLookScopedGenericCameraWordUsesScope — «что сейчас на камере» в
// карточке «на гараже» не должно выбрать первую попавшуюся «Камера
// 192.168.1.103» по общему слову «камера» в названии.
func TestLookScopedGenericCameraWordUsesScope(t *testing.T) {
	garage := uuid.New()
	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{Image: []byte{0xFF, 0xD8}}}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Камера 192.168.1.103", Enabled: true},
		{ID: uuid.New(), Name: "Камера 192.168.1.104", Enabled: true},
		{ID: garage, Name: "на гараже", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "что сейчас на камере", garage, nil)
	if result.Payload == nil {
		t.Fatalf("кадр не снят: %+v", result)
	}
	if mcp.cameraID != garage {
		t.Errorf("выбрана камера %v, ожидалась камера из карточки %v", mcp.cameraID, garage)
	}
}

// TestLookScopedGenericCameraWordWithoutScope — без области общее слово
// ничего не различает: подсказка вместо случайной камеры.
func TestLookScopedGenericCameraWordWithoutScope(t *testing.T) {
	mcp := &fakeCameraMCP{}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Камера 192.168.1.103", Enabled: true},
		{ID: uuid.New(), Name: "Камера 192.168.1.104", Enabled: true},
	}}, nil, nil, nil).WithCameraMCP(mcp)

	result := bot.lookScoped(context.Background(), "что сейчас на камере", uuid.Nil, nil)
	if result.Payload != nil || mcp.calls != 0 {
		t.Fatalf("выбрана случайная камера: %+v, вызовов %d", result, mcp.calls)
	}
	if !strings.Contains(result.Message, "Не понял, с какой камеры") {
		t.Errorf("ожидалась подсказка: %q", result.Message)
	}
}

// TestLookReplySendsPhotoToTelegram — в Telegram живой кадр уходит фото с
// подписью: камера, время, «сейчас» и описание кадра.
func TestLookReplySendsPhotoToTelegram(t *testing.T) {
	tg := &fakeTelegram{}
	srv := httptest.NewServer(tg.handler(t))
	defer srv.Close()

	restore := notify.UseAPIBase(srv.URL)
	defer restore()

	mcp := &fakeCameraMCP{res: &service.CameraMCPResult{
		Image: []byte{0xFF, 0xD8, 0xFF, 0xE0}, MIME: "image/jpeg",
	}}
	capr := &fakeCaptioner{text: "Пустой двор, снег."}
	bot := New(Config{}, fakeSettings{}, fakeStore{cameras: []Camera{
		{ID: uuid.New(), Name: "Гараж", Enabled: true},
	}}, nil, nil, nil).WithMedia(nil, capr, "model").WithCameraMCP(mcp)

	if !bot.lookReply(context.Background(), mustClient(t), "TOKEN", 42, "посмотри, что сейчас на гараже") {
		t.Fatal("просьба посмотреть не распознана")
	}
	if len(tg.media) != 1 || tg.media[0].Kind != "photo" {
		t.Fatalf("отправлено: %+v", tg.media)
	}
	if !strings.Contains(tg.media[0].Caption, "Гараж") ||
		!strings.Contains(tg.media[0].Caption, "Пустой двор") {
		t.Errorf("подпись = %q", tg.media[0].Caption)
	}
}
