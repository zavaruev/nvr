package agentmcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/jwtauth/v5"
	"github.com/google/uuid"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nvr/backend/internal/api/middleware"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
	"github.com/nvr/backend/internal/telegrambot"
)

// adminUser достаточно для любой проверки прав: роль администратора
// проходит все проверки в domain.User.HasPermission.
func adminUser() *domain.User { return &domain.User{Role: domain.RoleAdmin} }

// viewerUser без прав, кроме перечисленных явно.
func viewerUser(perms ...string) *domain.User {
	m := map[string]any{}
	for _, p := range perms {
		m[p] = true
	}
	return &domain.User{Role: domain.RoleViewer, Permissions: m}
}

func withUser(ctx context.Context, u *domain.User) context.Context {
	return middleware.ContextWithUser(ctx, u)
}

// okJSON отвечает фиксированным JSON и отмечает, что его вызвали.
func okJSON(called *bool, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if called != nil {
			*called = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func TestCamerasListRefusesWithoutPermission(t *testing.T) {
	called := false
	o := Options{CamerasList: okJSON(&called, `{"cameras":[]}`)}
	ctx := withUser(context.Background(), viewerUser())
	if _, _, err := o.camerasList(ctx, nil, camerasListIn{}); err == nil {
		t.Fatal("expected a permission error")
	}
	if called {
		t.Fatal("the handler must not run without the permission")
	}
}

func TestCamerasListPassesTheHandlerResult(t *testing.T) {
	o := Options{CamerasList: okJSON(nil, `{"cameras":[{"id":"c1","name":"Гостиная"}],"total":1}`)}
	ctx := withUser(context.Background(), adminUser())
	_, res, err := o.camerasList(ctx, nil, camerasListIn{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m, _ := res.(map[string]any)
	if m["total"] != float64(1) {
		t.Fatalf("handler result not passed through: %#v", res)
	}
}

type camStub []domain.Camera

func (c camStub) List(context.Context) ([]domain.Camera, error) { return c, nil }

func TestEventsListBuildsTheQueryFromAName(t *testing.T) {
	id := uuid.New()
	var got string
	o := Options{
		Cameras: camStub{{ID: id, Name: "Гостиная"}},
		EventsList: func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"events":[],"total":0}`)
		},
	}
	ctx := withUser(context.Background(), adminUser())
	_, _, err := o.eventsList(ctx, nil, eventsListIn{Camera: "гостиная", From: "2026-12-07", ObjectClass: "person", PageSize: 5})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{"camera_id=" + id.String(), "object_class=person", "page_size=5"} {
		if !strings.Contains(got, want) {
			t.Errorf("query %q does not contain %q", got, want)
		}
	}
	// Сами даты проверяются в TestEventsListNormalisesDocumentedDates: там важно
	// не «попало в строку», а то, что REST-обработчик сможет их прочитать.
}

func TestEventsListRefusesAnUnknownCamera(t *testing.T) {
	o := Options{Cameras: camStub{{ID: uuid.New(), Name: "Кухня"}}}
	ctx := withUser(context.Background(), adminUser())
	if _, _, err := o.eventsList(ctx, nil, eventsListIn{Camera: "гараж"}); err == nil {
		t.Fatal("expected an error for an unknown camera")
	}
}

func TestFaceAppearancesResolvesThePersonName(t *testing.T) {
	faceID := uuid.New()
	var gotPath string
	o := Options{
		FacesList: okJSON(nil, `{"faces":[{"id":"`+faceID.String()+`","name":"Катя"}],"total":1}`),
		FaceAppearances: func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"appearances":[]}`)
		},
	}
	ctx := withUser(context.Background(), adminUser())
	if _, _, err := o.faceAppearances(ctx, nil, faceAppearancesIn{Person: "катя", Days: 7}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(gotPath, faceID.String()) {
		t.Fatalf("path %q does not carry the resolved face id %s", gotPath, faceID)
	}
}

func TestWatchCreateNeedsManageAndForcesPush(t *testing.T) {
	var body string
	h := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}
	o := Options{WatchCreate: h}

	ctx := withUser(context.Background(), viewerUser(domain.PermEventsView))
	if _, _, err := o.watchTaskCreate(ctx, nil, watchCreateIn{Title: "x"}); err == nil {
		t.Fatal("expected a permission error for a view-only user")
	}

	ctx = withUser(context.Background(), adminUser())
	o = Options{WatchCreate: h, Cameras: camStub{{ID: uuid.New(), Name: "Кухня"}}}
	if _, _, err := o.watchTaskCreate(ctx, nil, watchCreateIn{Title: "номер 132", ObjectClasses: []string{"car"}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(body, `"channel":"push"`) {
		t.Fatalf("channel push not forced: %s", body)
	}
	if !strings.Contains(body, `"object_classes":["car"]`) {
		t.Fatalf("criteria not forwarded: %s", body)
	}
}

// Камеры задачи наблюдения проверяются так же, как при доступе к событию:
// подставленный id не должен превратиться в подписку на чужую камеру, а
// пустой список в API значит «любая» - его нужно свести к видимым.
func TestWatchCreateValidatesCameras(t *testing.T) {
	var body string
	h := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}
	ctx := withUser(context.Background(), adminUser())

	o := Options{WatchCreate: h, Cameras: camStub{}}
	if _, _, err := o.watchTaskCreate(ctx, nil, watchCreateIn{Title: "x", CameraIDs: []string{"кухня"}}); err == nil {
		t.Fatal("a non-UUID camera id must be refused")
	}

	id := uuid.New()
	o = Options{WatchCreate: h, Cameras: camStub{{ID: id, Name: "Кухня"}}}
	if _, _, err := o.watchTaskCreate(ctx, nil, watchCreateIn{Title: "x"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(body, id.String()) {
		t.Fatalf("an omitted camera list must be resolved to the visible cameras, body: %s", body)
	}
}

func TestMediaURLIsShortLivedAndKeepsTheCaller(t *testing.T) {
	ta := jwtauth.New("HS256", []byte("test-secret"), nil)
	o := Options{TokenAuth: ta, PublicURL: "http://nvr.local"}

	tok := jwt.New()
	_ = tok.Set("user_id", "u-1")
	_ = tok.Set("role", "admin")
	ctx := jwtauth.NewContext(context.Background(), tok, nil)

	link, err := o.mediaURL(ctx, "local:/nvr/video/a b.mp4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(link, "path=local%3A%2Fnvr%2Fvideo%2Fa+b.mp4") {
		t.Fatalf("path not escaped: %s", link)
	}
	raw := link[strings.Index(link, "jwt=")+4:]
	verified, err := jwtauth.VerifyToken(ta, raw)
	if err != nil {
		t.Fatalf("minted token does not verify: %v", err)
	}
	if lifetime := verified.Expiration().Sub(verified.IssuedAt()); lifetime != 5*time.Minute {
		t.Fatalf("lifetime = %s, want 5m", lifetime)
	}
	if uid, _ := verified.Get("user_id"); uid != "u-1" {
		t.Fatalf("claims not carried: %v", uid)
	}
}

// Ссылка на клип не должна быть пропуском в остальной API: она несёт только
// пользователя и конкретную запись, которую разрешает скачать (Qodo, PR #22).
func TestMediaURLIsBoundToTheRecordingAndNothingElse(t *testing.T) {
	ta := jwtauth.New("HS256", []byte("test-secret"), nil)
	o := Options{TokenAuth: ta, PublicURL: "http://nvr.local"}

	tok := jwt.New()
	_ = tok.Set("user_id", "u-1")
	_ = tok.Set("role", "admin")
	_ = tok.Set("permissions", map[string]any{"users.manage": true})
	ctx := jwtauth.NewContext(context.Background(), tok, nil)

	link, err := o.mediaURL(ctx, "local:/nvr/video/a.mp4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	raw := link[strings.Index(link, "jwt=")+4:]
	verified, err := jwtauth.VerifyToken(ta, raw)
	if err != nil {
		t.Fatalf("minted token does not verify: %v", err)
	}
	if p, _ := verified.Get("clip_path"); p != "local:/nvr/video/a.mp4" {
		t.Fatalf("clip_path = %v, want the recording path", p)
	}
	for _, forbidden := range []string{"role", "permissions"} {
		if v, ok := verified.Get(forbidden); ok {
			t.Fatalf("the clip link carries %q (%v): it would be a full account credential", forbidden, v)
		}
	}
	if uid, _ := verified.Get("user_id"); uid != "u-1" {
		t.Fatalf("user_id not carried: %v", uid)
	}
}

func TestFindCameraMatchesIDNameAndPart(t *testing.T) {
	id := uuid.New()
	o := Options{Cameras: camStub{{ID: id, Name: "Гостиная"}, {ID: uuid.New(), Name: "Кухня"}}}
	ctx := context.Background()
	for _, ref := range []string{id.String(), "гостиная", "ГОСТИ"} {
		cam, err := o.findCamera(ctx, ref)
		if err != nil || cam.ID != id {
			t.Fatalf("findCamera(%q) = %v, %v", ref, cam, err)
		}
	}
}

func TestServerListsAllTools(t *testing.T) {
	ctx := context.Background()
	server := NewServer(Options{})
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(ctx, t1, nil) }()
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"cameras_list", "camera_snapshot", "camera_clip", "events_list",
		"faces_list", "face_appearances", "archive_search", "assistant_ask",
		"watch_tasks_list", "watch_task_create", "watch_task_update", "watch_task_delete"} {
		if !names[want] {
			t.Errorf("tool %q missing", want)
		}
	}
}

// Список камер REST отдаёт МАССИВОМ верхнего уровня, а разбор ответа -
// объектом. До исправления массив попадал в поле raw строкой, и клиенту
// приходилось разбирать JSON внутри JSON.
func TestCamerasListKeepsAnArrayAnswerStructured(t *testing.T) {
	o := Options{CamerasList: okJSON(nil, `[{"id":"c1","name":"Лобби"}]`)}
	ctx := withUser(context.Background(), adminUser())
	_, res, err := o.camerasList(ctx, nil, camerasListIn{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m, _ := res.(map[string]any)
	if _, raw := m["raw"]; raw {
		t.Fatalf("the camera array was turned into raw text: %#v", res)
	}
	cams, _ := m["cameras"].([]any)
	if len(cams) != 1 {
		t.Fatalf("cameras not structured: %#v", res)
	}
}

func TestCamerasListKeepsAnEmptyArrayStructured(t *testing.T) {
	o := Options{CamerasList: okJSON(nil, `[]`)}
	ctx := withUser(context.Background(), adminUser())
	_, res, err := o.camerasList(ctx, nil, camerasListIn{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m, _ := res.(map[string]any)
	if _, raw := m["raw"]; raw {
		t.Fatalf("an empty array must not become raw text: %#v", res)
	}
	if _, ok := m["cameras"]; !ok {
		t.Fatalf("empty list must still answer a cameras field: %#v", res)
	}
}

// Инструмент обещает «2026-12-07» и время без зоны, а REST-обработчик событий
// читает только RFC3339 и секунды Unix: непрочитанное ограничение он молча
// выбрасывает, и поиск отвечает за все времена.
func TestEventsListNormalisesDocumentedDates(t *testing.T) {
	var fromQ, toQ string
	o := Options{EventsList: func(w http.ResponseWriter, r *http.Request) {
		fromQ, toQ = r.URL.Query().Get("from"), r.URL.Query().Get("to")
		_, _ = io.WriteString(w, `{"events":[],"total":0}`)
	}}
	ctx := withUser(context.Background(), adminUser())

	if _, _, err := o.eventsList(ctx, nil, eventsListIn{From: "2026-12-07", To: "2026-12-07T15:04:05"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	from, err := time.Parse(time.RFC3339, fromQ)
	if err != nil {
		t.Fatalf("from=%q is not RFC3339: %v", fromQ, err)
	}
	if from.Day() != 7 || from.Hour() != 0 || from.Minute() != 0 {
		t.Fatalf("date-only from must mean the start of that day, got %s", from)
	}
	to, err := time.Parse(time.RFC3339, toQ)
	if err != nil {
		t.Fatalf("to=%q is not RFC3339: %v", toQ, err)
	}
	if to.Day() != 7 || to.Hour() != 15 || to.Minute() != 4 || to.Second() != 5 {
		t.Fatalf("zoneless time lost its value, got %s", to)
	}

	// Дата без времени в «to» - весь день: запрос в БД сравнивает timestamp <= to.
	if _, _, err := o.eventsList(ctx, nil, eventsListIn{To: "2026-12-07"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	end, err := time.Parse(time.RFC3339, toQ)
	if err != nil || end.Hour() != 23 || end.Minute() != 59 {
		t.Fatalf("date-only to must mean the end of that day, got %q (%v)", toQ, err)
	}
}

func TestEventsListRefusesAnUnparsableDate(t *testing.T) {
	o := Options{EventsList: okJSON(nil, `{"events":[],"total":0}`)}
	ctx := withUser(context.Background(), adminUser())
	if _, _, err := o.eventsList(ctx, nil, eventsListIn{From: "вчера"}); err == nil {
		t.Fatal("a bound the REST cannot read must be an error, not silently dropped")
	}
}

// Два совпадения по части имени - это не повод взять первое: инструмент
// включит чужую камеру. Нужен отказ с просьбой уточнить.
func TestFindCameraRefusesAmbiguousNames(t *testing.T) {
	o := Options{Cameras: camStub{
		{ID: uuid.New(), Name: "Подъезд 1"},
		{ID: uuid.New(), Name: "Подъезд 2"},
	}}
	if _, err := o.findCamera(context.Background(), "подъезд"); err == nil {
		t.Fatal("two cameras match «подъезд»: must ask for a more specific name or an id")
	}
}

func TestFindCameraPrefersTheExactName(t *testing.T) {
	want := uuid.New()
	o := Options{Cameras: camStub{
		{ID: uuid.New(), Name: "Кухня-2"},
		{ID: want, Name: "Кухня"},
	}}
	cam, err := o.findCamera(context.Background(), "кухня")
	if err != nil || cam.ID != want {
		t.Fatalf("exact name must win over a partial match: %v, %v", cam, err)
	}
}

func TestFaceAppearancesRefusesAmbiguousPerson(t *testing.T) {
	called := false
	o := Options{
		FacesList: okJSON(nil, `{"faces":[{"id":"f1","name":"Катерина"},{"id":"f2","name":"Катя Смирнова"}]}`),
		FaceAppearances: func(w http.ResponseWriter, r *http.Request) {
			called = true
			_, _ = io.WriteString(w, `{"appearances":[]}`)
		},
	}
	ctx := withUser(context.Background(), adminUser())
	_, _, err := o.faceAppearances(ctx, nil, faceAppearancesIn{Person: "кат"})
	if err == nil {
		t.Fatal("two faces match «кат»: must ask for a fuller name or a face_id")
	}
	if called {
		t.Fatal("the handler must not run on an ambiguous name")
	}
	if !strings.Contains(err.Error(), "неоднознач") && !strings.Contains(err.Error(), "уточн") {
		t.Fatalf("the error must ask for a more specific name, got: %v", err)
	}
}

// Задача наблюдения уходит push-ом: он шлёт текст и идентификаторы, но не
// вложения. Рекламировать send_snapshot/send_clip в схеме - значит обещать
// доставку, которой нет (Qodo, PR #22).
func TestWatchCreateDoesNotAdvertiseUndeliverableAttachments(t *testing.T) {
	ctx := context.Background()
	server := NewServer(Options{})
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(ctx, t1, nil) }()
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name != "watch_task_create" {
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("schema: %v", err)
		}
		for _, bad := range []string{"send_snapshot", "send_clip"} {
			if strings.Contains(string(raw), bad) {
				t.Fatalf("watch_task_create advertises %q, but push delivery cannot send it: %s", bad, raw)
			}
		}
		return
	}
	t.Fatal("watch_task_create not listed")
}

// deadlineWriter запоминает срок записи, который выставил обработчик.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
	set      bool
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.deadline, d.set = t, true
	return nil
}

// Ассистент отвечает до 60 секунд, а у сервера WriteTimeout 30: без
// продления срока записи готовый ответ теряется по дороге к клиенту.
func TestHandlerExtendsTheWriteDeadlinePastTheAssistantBudget(t *testing.T) {
	h := Handler(Options{})
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if !w.set {
		t.Fatal("the handler did not set a write deadline: a 60s assistant answer dies at the server's 30s WriteTimeout")
	}
	if left := time.Until(w.deadline); left < 70*time.Second {
		t.Fatalf("write deadline in %s is too short for the 60s assistant budget", left)
	}
}

// previewStub — заглушка живого кадра: отдаёт заданные байты или ошибку и
// запоминает, какую камеру и ширину просили.
type previewStub struct {
	frame    []byte
	mime     string
	err      error
	calls    int
	gotID    uuid.UUID
	gotWidth int
}

func (p *previewStub) LiveFrame(_ context.Context, id uuid.UUID, width int) ([]byte, string, error) {
	p.calls++
	p.gotID, p.gotWidth = id, width
	return p.frame, p.mime, p.err
}

// На «покажи камеру» инструмент должен отдавать текущий кадр, а не снимок
// последнего события: тот может быть часовой давности при живой камере.
func TestCameraSnapshotReturnsTheLiveFrame(t *testing.T) {
	id := uuid.New()
	p := &previewStub{frame: []byte{0xFF, 0xD8, 0xFF, 0xD9}, mime: "image/jpeg"}
	// Хранилище снимков тоже подключено, но с пустой базой: оно отвечает
	// ошибкой на любое чтение. Если инструмент сначала спросит снимок
	// события, тест упадёт с этой ошибкой вместо кадра, — так проверяется
	// именно приоритет живого кадра, а не просто его наличие.
	o := Options{
		Cameras:  camStub{{ID: id, Name: "Кухня"}},
		Preview:  p,
		BotStore: telegrambot.NewPGStore(nil),
		Storage:  &service.StorageService{},
	}
	ctx := withUser(context.Background(), adminUser())

	res, _, err := o.cameraSnapshot(ctx, nil, cameraSnapshotIn{Camera: "Кухня"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.calls != 1 || p.gotID != id || p.gotWidth != 0 {
		// Ширина 0 — договорённость инструмента с сервисом: «размер по
		// умолчанию для превью», конкретный предел держит сам сервис.
		t.Fatalf("LiveFrame called %d times for %s width %d, want 1 call for the asked camera at the default width", p.calls, p.gotID, p.gotWidth)
	}
	if len(res.Content) != 2 {
		t.Fatalf("got %d content parts, want text + image", len(res.Content))
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(text.Text, "живой кадр") || strings.Contains(text.Text, "снимок события") {
		t.Fatalf("caption does not name the live frame (or names an event snapshot): %#v", res.Content[0])
	}
	img, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || len(img.Data) != 4 || img.MIMEType != "image/jpeg" {
		t.Fatalf("image part is not the live frame: %#v", res.Content[1])
	}
}

// Если живой кадр не получился, ошибка должна говорить именно об этом и
// сохранять исходную причину, а не «снимков нет»: иначе ни пользователь,
// ни агент не поймут, что случилось с камерой.
func TestCameraSnapshotReportsTheLiveFailure(t *testing.T) {
	id := uuid.New()
	p := &previewStub{err: errors.New("камера занята")}
	o := Options{Cameras: camStub{{ID: id, Name: "Кухня"}}, Preview: p}
	ctx := withUser(context.Background(), adminUser())

	_, _, err := o.cameraSnapshot(ctx, nil, cameraSnapshotIn{Camera: "Кухня"})
	if err == nil || !strings.Contains(err.Error(), "живой кадр не получен") || !strings.Contains(err.Error(), "камера занята") {
		t.Fatalf("want a live-frame error carrying its cause, got %v", err)
	}
}

// Причина неудачи живого кадра не должна теряться и тогда, когда запасной
// путь тоже падает: раньше ошибка базы отвечала сама по себе, и исходная
// причина («камера занята») из ответа пропадала.
func TestCameraSnapshotLiveFailureSurvivesSnapshotError(t *testing.T) {
	id := uuid.New()
	p := &previewStub{err: errors.New("камера занята")}
	o := Options{
		Cameras:  camStub{{ID: id, Name: "Кухня"}},
		Preview:  p,
		BotStore: telegrambot.NewPGStore(nil), // база недоступна: чтение снимка упадёт
		Storage:  &service.StorageService{},
	}
	ctx := withUser(context.Background(), adminUser())

	_, _, err := o.cameraSnapshot(ctx, nil, cameraSnapshotIn{Camera: "Кухня"})
	if err == nil || !strings.Contains(err.Error(), "камера занята") || !strings.Contains(err.Error(), "не удалось прочитать снимок") {
		t.Fatalf("want both the live cause and the snapshot error, got %v", err)
	}
}

// Пустой кадр без ошибки — не успех: выдать его за картинку нельзя, а в
// ошибке нужно прямо сказать, что кадр был пуст.
func TestCameraSnapshotEmptyLiveFrameIsNotSuccess(t *testing.T) {
	id := uuid.New()
	p := &previewStub{frame: nil, mime: "image/jpeg"}
	o := Options{Cameras: camStub{{ID: id, Name: "Кухня"}}, Preview: p}
	ctx := withUser(context.Background(), adminUser())

	_, _, err := o.cameraSnapshot(ctx, nil, cameraSnapshotIn{Camera: "Кухня"})
	if err == nil || !strings.Contains(err.Error(), "пустой кадр") {
		t.Fatalf("want an empty-frame error, got %v", err)
	}
}

// Живой путь не должен обходить проверку прав: без права на события камера
// даже не спрашивается, иначе любой токен с доступом к MCP видел бы кадры.
func TestCameraSnapshotRefusesWithoutPermission(t *testing.T) {
	id := uuid.New()
	p := &previewStub{frame: []byte{0xFF, 0xD8, 0xFF, 0xD9}, mime: "image/jpeg"}
	o := Options{Cameras: camStub{{ID: id, Name: "Кухня"}}, Preview: p}
	ctx := withUser(context.Background(), viewerUser())

	if _, _, err := o.cameraSnapshot(ctx, nil, cameraSnapshotIn{Camera: "Кухня"}); err == nil {
		t.Fatal("expected a permission error")
	}
	if p.calls != 0 {
		t.Fatalf("the camera must not be asked without the permission, got %d calls", p.calls)
	}
}
