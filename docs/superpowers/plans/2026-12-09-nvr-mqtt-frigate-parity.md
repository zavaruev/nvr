# MQTT-шина NVR, совместимая с Frigate — план реализации

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** NVR публикует свои события, состояния и счётчики в MQTT в формате Frigate под префиксом `nvr/`, с управляющими топиками и без блокировки обработки детекций.

**Architecture:** Новый пакет `backend/internal/mqtt` содержит MQTT-клиент (paho, LWT, ограниченная неблокирующая очередь), Bridge между внутренними источниками и темами, сборку Frigate-совместимых payload и обработку команд. События детекции и звука подключаются к Bridge тем же способом, что вебхуки (интерфейс в пакете nats), подписи/СКУД/состояние каналов идут из `live.Hub`, счётчики объектов — из `live.TrackStore`, готовность клипа — из `RecordingManager.OnSaved`. Всё подключается в `cmd/server/main.go`.

**Tech Stack:** Go (go.mod 1.25), paho.mqtt.golang, chi/pgx/zerolog, Home Assistant mosquitto на `192.168.22.111:1883`.

**Spec:** `docs/superpowers/specs/2026-12-09-nvr-mqtt-frigate-parity-design.md`

## Global Constraints

- Комментарии в коде — по-русски и объясняют «почему», а не «что» (AGENTS.md).
- Не коммитить: коммит только по явной команде владельца (AGENTS.md). Шаги «Commit» в задачах заменены проверкой.
- Сборка: `cd backend && go build ./...`; тесты: `go test ./...`.
- Рабочий брокер: `mqtt://192.168.22.111:1883`, без пароля (во Frigate учётных данных нет). Пустой `MQTT_URL` выключает всю подсистему.
- Префикс тем по умолчанию `nvr`.
- Формат сообщений повторяет Frigate; темы, которых в NVR нет, не подделываются и документируются в `docs/MQTT.md`.
- Paho подключается с LWT `<prefix>/available` = `offline` (retained).
- Go-инструментарий в этом окружении: `/tmp/nvr-go-1000/go/bin/go` (докачан для проверки; в репозиторий не входит).

## Review Focus

- Камера пропала или кадры перестали идти, а счётчики в HA остались на последнем значении → сброс в 0 по простою и офлайну.
- Процесс перезапустился между `new` и `end`, автоматизация осталась ON → закрытие старых событий из базы при старте.
- Клип сохранён позже `MQTT_EVENT_TTL` → `update` после `end` не публикуется.
- Брокер недоступен или медленный, а детекция встала → ограниченная очередь и неблокирующая публикация.
- Камеру переименовали или удалили → старые retained-топики не должны висеть вечно.

---

### Task 1: Конфигурация и MQTT-клиент

**Files:**
- Create: `backend/internal/mqtt/options.go`
- Create: `backend/internal/mqtt/client.go`
- Create: `backend/internal/mqtt/client_test.go`
- Modify: `backend/internal/config/config.go`
- Modify: `backend/go.mod`, `backend/go.sum` (paho)

**Interfaces:**
- Produces:
  - `mqtt.Options{URL, TopicPrefix, ClientID string; ControlEnabled bool; StatsInterval, AudioOffDelay, EventTTL time.Duration}`
  - `mqtt.NewClient(opts Options) *Client`
  - `(*Client) Run(ctx context.Context) error`
  - `(*Client) Publish(topic string, payload []byte, retain bool)`
  - `(*Client) Subscribe(topic string, handler func([]byte))`
  - `(*Client) OnConnect(f func())`
  - `(*Client) Prefix() string`
  - `config.Config.MQTTURL`, `MQTTTopicPrefix`, `MQTTClientID`, `MQTTControlEnabled bool`, `MQTTStatsInterval`, `MQTTAudioOffDelay`, `MQTTEventTTL int`

- [ ] **Step 1: Добавить paho и убедиться, что модуль скачивается**

Run: `export PATH=/tmp/nvr-go-1000/go/bin:$PATH && cd backend && go get github.com/eclipse/paho.mqtt.golang@v1.5.1 && go mod tidy`
Expected: `go.mod` содержит paho.

- [ ] **Step 2: Написать падающий тест очереди**

```go
func TestPublishDoesNotBlockWhenQueueFull(t *testing.T) {
    raw := &fakeRaw{}
    c := newClientWithRaw(Options{TopicPrefix: "nvr"}, raw, 1)
    c.Publish("nvr/a", []byte("1"), false)
    done := make(chan struct{})
    go func() { c.Publish("nvr/b", []byte("2"), false); close(done) }()
    select {
    case <-done:
    case <-time.After(100 * time.Millisecond):
        t.Fatal("Publish blocked on a full queue")
    }
    if c.Dropped() != 1 { t.Fatalf("Dropped() = %d, want 1", c.Dropped()) }
}
```

- [ ] **Step 3: Запустить и убедиться, что тест не компилируется**

Run: `go test ./internal/mqtt/ -run TestPublishDoesNotBlock -v`
Expected: FAIL — `undefined: newClientWithRaw`.

- [ ] **Step 4: Реализовать `options.go` и `client.go`**

`Options.withDefaults()`: пустой префикс → `nvr`, нулевые интервалы → 60s/30s/600s. Клиент держит `queue chan message` (буфер задаётся при создании, в бою 1024), `RawClient` интерфейс (`Connect`, `Disconnect`, `Publish(topic string, payload []byte, retain bool) error`, `Subscribe(topic string, handler func([]byte)) error`) и paho-реализацию. `Publish` — `select { case c.queue <- m: default: atomic.AddUint64(&c.dropped, 1) }`. `Run` подключается, публикует `online` retained, вызывает `OnConnect`-колбэки (для перепубликации состояния после реконнекта), затем в цикле разбирает очередь до отмены `ctx`; при выходе публикует `stopped` retained и отключается.

- [ ] **Step 5: Прогнать тесты**

Run: `go test ./internal/mqtt/ -v`
Expected: PASS.

- [ ] **Step 6: Добавить переменные окружения в `config.go`**

```go
MQTTURL:            envStr("MQTT_URL", ""),
MQTTTopicPrefix:    envStr("MQTT_TOPIC_PREFIX", "nvr"),
MQTTClientID:       envStr("MQTT_CLIENT_ID", ""),
MQTTControlEnabled: envBool("MQTT_CONTROL_ENABLED", false),
MQTTStatsInterval:  envInt("MQTT_STATS_INTERVAL", 60),
MQTTAudioOffDelay:  envInt("MQTT_AUDIO_OFF_DELAY", 30),
MQTTEventTTL:       envInt("MQTT_EVENT_TTL", 600),
```

- [ ] **Step 7: Сборка**

Run: `go build ./...`
Expected: успех.

---

### Task 2: Slug камер и имена тем

**Files:**
- Create: `backend/internal/mqtt/slug.go`
- Create: `backend/internal/mqtt/topics.go`
- Create: `backend/internal/mqtt/slug_test.go`
- Create: `backend/internal/mqtt/topics_test.go`

**Interfaces:**
- Produces:
  - `mqtt.CameraInfo{ID uuid.UUID; Name, Status string}`
  - `mqtt.CameraSlug(name string, id uuid.UUID) string`
  - `mqtt.CameraSlugs(cams []CameraInfo) map[uuid.UUID]string`
  - `mqtt.NewTopics(prefix string) Topics` и методы тем из спека (`Available`, `Events`, `TrackedObjectUpdate`, `Stats`, `CameraActivity`, `OnConnect`, `Access`, `Camera`, `Object`, `ObjectActive`, `ObjectSnapshot`, `AudioType`, `AudioDBFS`, `Status`, `ToggleState`, `ToggleSet`, `PTZ`).

- [ ] **Step 1: Написать падающие тесты**

```go
func TestCameraSlug(t *testing.T) {
    cases := []struct{ name string; want string }{
        {"Прихожая", "prihozhaya"},
        {"Front Door", "front_door"},
        {"cam #1", "cam_1"},
    }
    for _, c := range cases {
        if got := CameraSlug(c.name, uuid.Nil); got != c.want {
            t.Errorf("CameraSlug(%q) = %q, want %q", c.name, got, c.want)
        }
    }
    if got := CameraSlug("", uuid.MustParse("11111111-1111-1111-1111-111111111111")); got != "cam_11111111" {
        t.Errorf("empty name slug = %q", got)
    }
}

func TestCameraSlugsDeduplicates(t *testing.T) {
    id1 := uuid.MustParse("11111111-1111-1111-1111-111111111111")
    id2 := uuid.MustParse("22222222-2222-2222-2222-222222222222")
    got := CameraSlugs([]CameraInfo{{ID: id1, Name: "Двор"}, {ID: id2, Name: "двор"}})
    if got[id1] == got[id2] { t.Fatalf("slugs collide: %q", got[id1]) }
}
```

Темы:
```go
func TestTopics(t *testing.T) {
    tp := NewTopics("nvr")
    if got := tp.Object("front_door", "person"); got != "nvr/front_door/person" { t.Errorf("Object = %q", got) }
    if got := tp.ObjectSnapshot("front_door", "person"); got != "nvr/front_door/person/snapshot" { t.Errorf("Snapshot = %q", got) }
    if got := tp.ToggleSet("front_door", "detect"); got != "nvr/front_door/detect/set" { t.Errorf("ToggleSet = %q", got) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run 'TestCameraSlug|TestTopics' -v`
Expected: FAIL — `undefined: CameraSlug`.

- [ ] **Step 3: Реализовать**

Slug: нижний регистр, транслитерация кириллицы таблицей (`а→a ... я→ya`, `й→y`, `ь/ъ` → пусто), всё не из `[a-z0-9]` → `_`, сжатие повторов, обрезка `_`. Пусто → `cam_<first8(uuid)>`. `CameraSlugs` разрешает коллизии суффиксом `_<first8(uuid)>` всем, кроме первого (по возрастанию UUID, чтобы результат не зависел от порядка списка). Темы — склейка через `/` по таблице спека: `available`, `events`, `tracked_object_update`, `stats`, `camera_activity`, `onConnect`, `access`, `<slug>/<class>[/active|/snapshot]`, `<slug>/audio/<class>`, `<slug>/audio/dBFS`, `<slug>/status/<role>`, `<slug>/<feature>/state|set`, `<slug>/ptz`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run 'TestCameraSlug|TestCameraSlugs|TestTopics' -v`
Expected: PASS.

---

### Task 3: Payload события в формате Frigate

**Files:**
- Create: `backend/internal/mqtt/event.go`
- Create: `backend/internal/mqtt/event_test.go`

**Interfaces:**
- Consumes: `mqtt.CameraInfo`, `nats.MQTTDetectionEvent` (объявляется в Task 4; задачи 3 и 4 выполняются вместе — сначала типы).
- Produces:
  - `mqtt.EventState` (поля Frigate: `ID`, `Camera`, `CameraID`, `FrameTime`, `Snapshot *SnapshotInfo`, `Label`, `SubLabel any`, `TopScore`, `FalsePositive`, `StartTime`, `EndTime *float64`, `Score`, `Box []float64`, `Area`, `Ratio`, `Region []float64`, `CurrentZones []string`, `EnteredZones []string`, `Thumbnail *string`, `HasSnapshot`, `HasClip`, `Active`, `Stationary`, `MotionlessCount`, `PositionChanges`, `Attributes map[string]any`, `CurrentAttributes []any`, `RecognizedLicensePlate *string`, `RecognizedLicensePlateScore *float64`).
  - `mqtt.EventMessage{Type string; Before, After EventState}`.
  - `mqtt.EventFromDetection(ev nats.MQTTDetectionEvent, slug string) EventState`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestEventFromDetection(t *testing.T) {
    ev := nats.MQTTDetectionEvent{
        ID: uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"),
        CameraID: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
        CameraName: "Двор", Time: time.Unix(100, 500_000_000),
        ObjectClass: "person", Confidence: 0.9,
        BBox: map[string]float64{"x": 10, "y": 20, "w": 30, "h": 40},
        FrameW: 100, FrameH: 100,
        TriggerType: "object", TriggerDetail: "person",
        MatchType: "face", MatchedName: "Марина",
    }
    s := EventFromDetection(ev, "dvor")
    if s.Camera != "dvor" || s.Label != "person" || s.Score != 0.9 { t.Fatalf("state = %+v", s) }
    want := []float64{10, 20, 40, 60}
    for i := range want { if s.Box[i] != want[i] { t.Fatalf("box = %v, want %v", s.Box, want) } }
    if s.SubLabel != "Марина" { t.Fatalf("sub_label = %v", s.SubLabel) }
    if s.StartTime != 100.5 { t.Fatalf("start_time = %v", s.StartTime) }
}

func TestEventMessageNewRepeatsState(t *testing.T) {
    s := EventState{ID: "x"}
    m := NewEventMessage("new", EventState{}, s)
    if m.Before.ID != "x" { t.Fatalf("before = %+v, want after", m.Before) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestEvent -v`
Expected: FAIL — `undefined: EventFromDetection`.

- [ ] **Step 3: Реализовать**

`box = [x, y, x+w, y+h]`, `area = w*h`, `ratio = w/h` (0 при h=0), `region = box`. `Snapshot` заполняется теми же числами, `Score` = confidence. `SubLabel`: при `MatchType == "face"` — строка с именем, иначе `nil`; `RecognizedLicensePlate` заполняется из `PlateText`. `FrameTime`/`StartTime` = unix-секунды с долями (`float64(t.UnixNano())/1e9`). `HasSnapshot = len(Snapshot) > 0` (поле payload, не изображения). `Active = true`. `NewEventMessage(kind string, prev, next EventState)`: для `new` `Before = next`, иначе `Before = prev`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestEvent -v`
Expected: PASS.

---

### Task 4: Подключение событий в пайплайне детекции

**Files:**
- Create: `backend/internal/nats/mqtt_event.go`
- Modify: `backend/internal/nats/detection_subscriber.go` (поля, `WithMQTT`, вызовы в `saveEvent` и `saveAudioEvent`)
- Create: `backend/internal/nats/mqtt_event_test.go`

**Interfaces:**
- Produces:
  - `nats.MQTTDispatcher` с `PublishDetection(ev MQTTDetectionEvent)` и `PublishAudio(ev MQTTAudioEvent)`.
  - `nats.MQTTDetectionEvent{ID uuid.UUID; CameraID uuid.UUID; CameraName string; Time time.Time; ObjectClass string; Confidence float64; BBox map[string]float64; FrameW, FrameH int; TriggerType, TriggerDetail, MatchType, MatchedName, PlateText string; Snapshot []byte}`.
  - `nats.MQTTAudioEvent{CameraID uuid.UUID; CameraName string; Time time.Time; Class string; Confidence, LoudnessDB, DurationSec float64}`.
  - `(*DetectionSubscriber) WithMQTT(d MQTTDispatcher) *DetectionSubscriber`.

- [ ] **Step 1: Написать падающий тест**

```go
type fakeMQTT struct{ det []MQTTDetectionEvent; audio []MQTTAudioEvent }
func (f *fakeMQTT) PublishDetection(ev MQTTDetectionEvent) { f.det = append(f.det, ev) }
func (f *fakeMQTT) PublishAudio(ev MQTTAudioEvent)         { f.audio = append(f.audio, ev) }

func TestSaveEventSendsMQTT(t *testing.T) {
    // подписка с пулом и фейковыми зависимостями, как в существующих тестах пакета
    ...
    fake := &fakeMQTT{}
    sub.WithMQTT(fake)
    // вызвать saveEvent с detection-событием, у которого есть SnapshotJPEG, номер и лицо
    ...
    if len(fake.det) != 1 { t.Fatalf("det = %d, want 1", len(fake.det)) }
    if fake.det[0].ID == uuid.Nil { t.Fatal("event id lost") }
    if len(fake.det[0].Snapshot) == 0 { t.Fatal("snapshot bytes lost") }
    if fake.det[0].PlateText != "А123ВС77" { t.Fatalf("plate = %q", fake.det[0].PlateText) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/nats/ -run TestSaveEventSendsMQTT -v`
Expected: FAIL — `undefined: fakeMQTT`.

- [ ] **Step 3: Реализовать**

В `saveEvent` сразу после блока `s.webhooks.Dispatch` (строка ~852) вызвать `s.mqtt.PublishDetection` с уже посчитанными `eventID`, `cameraName`, `match`, `trigger`, `detail`, `frameSize(ev.Metadata)` и снимком: `captionJPEG`, а если он пуст (хранилища нет) — декодировать `ev.SnapshotJPEG` тем же помощником. `PlateText` берётся из `ev.RecognizePlate.Text`. В `saveAudioEvent` после `s.notifier.NotifyEvent` вызвать `s.mqtt.PublishAudio`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/nats/ -run 'TestSaveEventSendsMQTT|TestSaveAudio' -v`
Expected: PASS.

---

### Task 5: Bridge — жизненный цикл события и восстановление при старте

**Files:**
- Create: `backend/internal/mqtt/bridge.go`
- Create: `backend/internal/mqtt/lifecycle.go`
- Create: `backend/internal/mqtt/lifecycle_test.go`

**Interfaces:**
- Consumes: `Client`, `Topics`, `EventFromDetection`, `NewEventMessage`.
- Produces:
  - `mqtt.Deps{Hub *live.Hub; Tracks *live.TrackStore; Cameras CameraSource; Control ControlSink; History EventHistory; Stats StatsSource}`
  - `mqtt.CameraSource` (`Cameras(ctx) ([]CameraInfo, error)`)
  - `mqtt.PastEvent{ID, CameraID uuid.UUID; Time time.Time}`
  - `mqtt.EventHistory` (`RecentEvents(ctx, since) ([]PastEvent, error)`; `EventClip(ctx, cameraID, at) (start, end time.Time, ok bool, err error)`)
  - `mqtt.NewBridge(client *Client, deps Deps) *Bridge`
  - `(*Bridge) Run(ctx context.Context)`
  - `(*Bridge) PublishDetection(ev nats.MQTTDetectionEvent)`
  - `(*Bridge) OnClipSaved(cameraID uuid.UUID, eventTime, clipStart, clipEnd time.Time)`

- [ ] **Step 1: Написать падающий тест**

```go
func TestEventLifecycle(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.PublishDetection(detection("id-1", "cam-1", time.Unix(100, 0)))
    if got := fake.types(); len(got) != 1 || got[0] != "new" { t.Fatalf("types = %v", got) }

    b.OnClipSaved(camID, time.Unix(100, 0), time.Unix(95, 0), time.Unix(115, 0))
    got := fake.types()
    if len(got) != 3 || got[1] != "update" || got[2] != "end" { t.Fatalf("types = %v", got) }
    last := fake.last()
    if !last.After.HasClip || last.After.EndTime == nil || *last.After.EndTime != 115 {
        t.Fatalf("end state = %+v", last.After)
    }
}

func TestLateClipAfterEndIsIgnored(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.PublishDetection(detection("id-1", "cam-1", time.Unix(100, 0)))
    b.expire(time.Unix(1000, 0))
    n := len(fake.msgs)
    b.OnClipSaved(camID, time.Unix(100, 0), time.Unix(95, 0), time.Unix(115, 0))
    if len(fake.msgs) != n { t.Fatalf("late clip published %d messages", len(fake.msgs)-n) }
}

func TestStartupClosesStaleEvents(t *testing.T) {
    hist := &fakeHistory{events: []PastEvent{{ID: uuid.New(), CameraID: camID, Time: time.Unix(100, 0)}}}
    fake := &fakePublisher{}
    b := newTestBridge(fake, hist)
    b.reconcile(context.Background(), time.Unix(1000, 0))
    if got := fake.types(); len(got) != 1 || got[0] != "end" { t.Fatalf("types = %v", got) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run 'TestEventLifecycle|TestLateClip|TestStartupCloses' -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

`Bridge` держит `mu`, `active map[uuid.UUID]*activeEvent{state EventState, ended bool, published EventState}`, `slugs`, `topics`, `client`, `deps`. `PublishDetection`: собрать `EventState` (slug из `slugs`), опубликовать `new` (retained=false), сохранить. `OnClipSaved`: под `mu` найти активные события этой камеры с `Time` в пределах ±1 с от `eventTime` и не `ended`; для каждого: `HasClip=true`, `EndTime=&clipEnd`, опубликовать `update`, затем `end`, пометить `ended`, удалить из `active`. `expire(now)`: для событий старше `EventTTL` без клипа опубликовать `end` с `EndTime=&startTime`, удалить. `Run`: подписаться на хаб (Task 10), тикеры 1s (счётчики, срок событий), запустить `reconcile` в начале: `RecentEvents(now-EventTTL)` → для каждого `end` (если `EventClip` нашёл клип, `has_clip=true` и `EndTime` = конец клипа). Все публикации идут через `Client.Publish`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run 'TestEventLifecycle|TestLateClip|TestStartupCloses' -v`
Expected: PASS.

---

### Task 6: Счётчики объектов и снимки по камерам

**Files:**
- Create: `backend/internal/mqtt/camera.go`
- Create: `backend/internal/mqtt/camera_test.go`

**Interfaces:**
- Consumes: `live.TrackStore`, `Topics`, `Client`, `EventState`.
- Produces: `(*Bridge) updateCounts(now time.Time)` и `(*Bridge) publishSnapshot(ev nats.MQTTDetectionEvent, slug string)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestCountsDistinctTracks(t *testing.T) {
    store := live.NewTrackStore()
    store.Put(live.TracksSnapshot{CameraID: camID.String(), Time: time.Now(),
        Boxes: []live.TrackBox{{Class: "person", TrackID: 1}, {Class: "person", TrackID: 1}, {Class: "car", TrackID: 2}}})
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.deps.Tracks = store
    b.updateCounts(time.Now())
    if got := fake.value("nvr/cam/person"); got != "1" { t.Fatalf("person = %q", got) }
    if got := fake.value("nvr/cam/car"); got != "1" { t.Fatalf("car = %q", got) }
    if got := fake.value("nvr/cam/all"); got != "2" { t.Fatalf("all = %q", got) }
}

func TestCountsResetOnStale(t *testing.T) {
    store := live.NewTrackStore()
    store.Put(live.TracksSnapshot{CameraID: camID.String(), Time: time.Unix(100, 0), Boxes: []live.TrackBox{{Class: "person", TrackID: 1}}})
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.deps.Tracks = store
    b.updateCounts(time.Unix(101, 0))
    b.updateCounts(time.Unix(120, 0))
    if got := fake.value("nvr/cam/person"); got != "0" { t.Fatalf("person = %q, want 0", got) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestCounts -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

Последний кадр камеры (TrackStore.Get), старше 10 с → все классы и `all` в 0. Иначе уникальные `TrackID` (рамки без `track_id` не считаются), по классам и `all`; публикуются retained только изменившиеся значения, а также `active` теми же числами. Классы, которые были раньше и исчезли, публикуются как 0. `publishSnapshot`: `<slug>/<class>/snapshot` = JPEG события, retained.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestCounts -v`
Expected: PASS.

---

### Task 7: Звуковые топики

**Files:**
- Create: `backend/internal/mqtt/audio.go`
- Create: `backend/internal/mqtt/audio_test.go`

**Interfaces:**
- Consumes: `nats.MQTTAudioEvent`, `Topics`, `Client`, `Options.AudioOffDelay`.
- Produces: `(*Bridge) PublishAudio(ev nats.MQTTAudioEvent)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestAudioOnThenOff(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.opts.AudioOffDelay = 20 * time.Millisecond
    b.PublishAudio(nats.MQTTAudioEvent{CameraID: camID, CameraName: "Двор", Class: "gunshot", LoudnessDB: -12, Time: time.Now()})
    if got := fake.value("nvr/cam/audio/gunshot"); got != "ON" { t.Fatalf("gunshot = %q", got) }
    if got := fake.value("nvr/cam/audio/all"); got != "ON" { t.Fatalf("all = %q", got) }
    if got := fake.value("nvr/cam/audio/dBFS"); got != "-12" { t.Fatalf("dBFS = %q", got) }
    time.Sleep(60 * time.Millisecond)
    if got := fake.value("nvr/cam/audio/gunshot"); got != "OFF" { t.Fatalf("gunshot after delay = %q", got) }
    if got := fake.value("nvr/cam/audio/all"); got != "OFF" { t.Fatalf("all after delay = %q", got) }
}
func TestAudioAllStaysOnWhileAnotherTypeActive(t *testing.T) { ... }
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestAudio -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

`audioState map[cameraSlug]map[class]*time.Timer`; на событие: `ON` retained для класса и `all`, `dBFS` со значением громкости; таймер на `AudioOffDelay` публикует `OFF` класса и `all`, если другие классы не активны. Классы публикуются как есть, без перевода в таксономию Frigate.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestAudio -v`
Expected: PASS.

---

### Task 8: Статусы камер и state-топики

**Files:**
- Create: `backend/internal/mqtt/status.go`
- Create: `backend/internal/mqtt/status_test.go`

**Interfaces:**
- Consumes: `CameraSource`, `Control` (`CameraSettings`), `live.Hub`.
- Produces: `(*Bridge) publishStatuses(ctx)` и `(*Bridge) publishToggleStates(ctx, slug string)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestStatusRoles(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.deps.Cameras = &fakeCameras{cams: []CameraInfo{{ID: camID, Name: "Двор", Status: "online"}}}
    b.deps.Control = &fakeControl{settings: CameraSettings{DetectionEnabled: true, RecordMode: "event", AudioDetect: true}}
    b.publishStatuses(context.Background())
    if got := fake.value("nvr/cam/status/detect"); got != "online" { t.Fatalf("detect = %q", got) }
    if got := fake.value("nvr/cam/status/record"); got != "online" { t.Fatalf("record = %q", got) }
    if got := fake.value("nvr/cam/status/audio"); got != "online" { t.Fatalf("audio = %q", got) }
}

func TestStatusDisabledWhenDetectionOff(t *testing.T) { ... wants "disabled" ... }
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestStatus -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

Для каждой камеры: `detect` = `offline`, если камера офлайн; `disabled`, если детекция выключена; иначе `online`. `record` = офлайн/`disabled` при `RecordMode == "off"`/`online`. `audio` = офлайн/`disabled` при `!AudioDetect`/`online`. State-топики: `detect`, `recordings`, `snapshots`, `audio`, `motion` → `ON`/`OFF` из `CameraSettings`. Изменения состояния каналов приходят из хаба (`stream`), по ним статусы перепубликуются.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestStatus -v`
Expected: PASS.

---

### Task 9: Команды `set`

**Files:**
- Create: `backend/internal/mqtt/commands.go`
- Create: `backend/internal/mqtt/commands_test.go`

**Interfaces:**
- Consumes: `Client.Subscribe`, `Control`, `ControlEnabled`.
- Produces: `(*Bridge) handleCommand(feature, slug string, payload []byte)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestDetectSetPersistsAndEchoesState(t *testing.T) {
    fake := &fakePublisher{}
    ctl := &fakeControl{}
    b := newTestBridge(fake, nil)
    b.deps.Control = ctl
    b.opts.ControlEnabled = true
    b.handleCommand("detect", "cam", []byte("OFF"))
    if !ctl.detectionCalled || ctl.detectionOn { t.Fatalf("control = %+v", ctl) }
    if got := fake.value("nvr/cam/detect/state"); got != "OFF" { t.Fatalf("state = %q", got) }
}

func TestCommandsIgnoredWhenControlDisabled(t *testing.T) {
    ctl := &fakeControl{}
    b := newTestBridge(&fakePublisher{}, nil)
    b.deps.Control = ctl
    b.handleCommand("detect", "cam", []byte("OFF"))
    if ctl.detectionCalled { t.Fatal("control called while disabled") }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestDetectSet -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

`Run` подписывается на `<prefix>/+/<feature>/set` для `detect`, `recordings`, `snapshots`, `audio`, `motion` (только при `ControlEnabled`). Значения `ON`/`OFF` (регистр не важен, после `TrimSpace`). `detect` → `SetDetectionEnabled`; `recordings` → `SetRecordMode("event")`/`("off")`; `snapshots` → `SetSaveSnapshots`; `audio` → `SetAudioDetection`; `motion` → `SetMotionEvents`. После записи перечитать `CameraSettings` и опубликовать state. Неизвестная камера или значение — предупреждение в журнал, ничего не менять.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestDetectSet -v`
Expected: PASS.

---

### Task 10: Подписи, `tracked_object_update`, СКУД

**Files:**
- Create: `backend/internal/mqtt/hub_events.go`
- Create: `backend/internal/mqtt/hub_events_test.go`

**Interfaces:**
- Consumes: `live.Hub`, `live.Event`, `Bridge.active`.
- Produces: `(*Bridge) handleLive(ev live.Event)` и `(*Bridge) publishTrackedUpdate(kind string, ev live.Event, extra map[string]any)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestCaptionUpdatesEvent(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.PublishDetection(detection("id-1", "cam-1", time.Unix(100, 0)))
    b.handleLive(live.Event{Type: "caption", EventID: "id-1", Caption: "человек в красной куртке"})
    last := fake.last()
    if last.Type != "update" { t.Fatalf("type = %q", last.Type) }
    if last.After.Attributes["description"] != "человек в красной куртке" { t.Fatalf("attrs = %v", last.After.Attributes) }
    upd := fake.lastTracked()
    if upd["type"] != "description" || upd["id"] != "id-1" { t.Fatalf("update = %v", upd) }
}

func TestAccessEvent(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    granted := true
    b.handleLive(live.Event{Type: "access", DoorID: "door-1", PersonName: "Марина", AccessGranted: &granted, Time: time.Unix(100, 0)})
    acc := fake.lastAccess()
    if acc["door_id"] != "door-1" || acc["access_granted"] != true { t.Fatalf("access = %v", acc) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run 'TestCaptionUpdates|TestAccessEvent' -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

`handleLive`: `caption` → найти событие по `EventID`, обновить `Attributes["description"]`, опубликовать `update` (клип/end не трогаются) и `tracked_object_update` `{"type":"description","id":...,"description":...}`; `access` → `nvr/access` плоским JSON (`id` из EventID, `door_id`, `controller_id`, `person_name`, `card_number`, `access_granted`, `timestamp`, `camera`, `snapshot_url`); `stream` → перепубликовать статус камеры (`online`/`offline`). Команда `<prefix>/onConnect` публикует `<prefix>/camera_activity` (`{"cameras": {<slug>: {"detect": <bool>, "record": <bool>, "audio": <bool>, "online": <bool>}}}`). `face`/`lpr` обновления публикуются при `new`, если в событии есть совпадение: `{"type":"face","id":...,"name":...,"score":null,"camera":...,"timestamp":...}` и `{"type":"lpr",...,"plate":...}`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run 'TestCaptionUpdates|TestAccessEvent' -v`
Expected: PASS.

---

### Task 11: PTZ

**Files:**
- Create: `backend/internal/mqtt/ptz.go`
- Create: `backend/internal/mqtt/ptz_test.go`

**Interfaces:**
- Consumes: `Control` (`PTZMove`, `PTZStop`, `PTZGotoPreset`, `PTZPresets`).
- Produces: `(*Bridge) handlePTZ(slug string, payload []byte)`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestPTZCommands(t *testing.T) {
    ctl := &fakeControl{}
    b := newTestBridge(&fakePublisher{}, nil)
    b.deps.Control = ctl
    b.handlePTZ("cam", []byte("MOVE_LEFT"))
    if !ctl.moved || ctl.pan >= 0 { t.Fatalf("move = %+v", ctl) }
    b.handlePTZ("cam", []byte("STOP"))
    if !ctl.stopped { t.Fatal("stop not called") }
    b.handlePTZ("cam", []byte("preset_Дом"))
    if ctl.presetToken != "tok-home" { t.Fatalf("preset = %q", ctl.presetToken) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestPTZ -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

`preset_<имя>` → найти пресет по имени в `PTZPresets` и `PTZGotoPreset(token)`; `MOVE_UP|DOWN|LEFT|RIGHT` → `PTZMove` с ненулевой скоростью по оси (0.8) и `durationMs = 0` (непрерывно до STOP); `ZOOM_IN|OUT` → `zoom ±0.8`; `STOP` → `PTZStop`. Автотрекер: `<slug>/ptz_autotracker/set` (`ON`/`OFF`) и `/state` через `Control` (расширение интерфейса методами `PTZTrackEnabled(ctx, id) (bool, error)` и `SetPTZTrackEnabled(ctx, id, on) error`).

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestPTZ -v`
Expected: PASS.

---

### Task 12: Статистика

**Files:**
- Create: `backend/internal/mqtt/stats.go`
- Create: `backend/internal/mqtt/stats_test.go`

**Interfaces:**
- Consumes: `StatsSource`.
- Produces: `(*Bridge) publishStats(ctx)` и `mqtt.StatsSource` (`Stats(ctx) map[string]any`).

- [ ] **Step 1: Написать падающий тест**

```go
func TestStatsPublished(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.deps.Stats = &fakeStats{data: map[string]any{"cpu_usages": map[string]any{"cpu": 12.5}}}
    b.publishStats(context.Background())
    var got map[string]any
    json.Unmarshal(fake.lastPayload("nvr/stats"), &got)
    if _, ok := got["cpu_usages"]; !ok { t.Fatalf("stats = %v", got) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestStats -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

Раз в `StatsInterval` публиковать retained `nvr/stats` с Frigate-совместимым подмножеством: `{"cpu_usages": {...}, "service": {"version": ..., "uptime": ...}, "cameras": {...}}`. Источник данных собирает адаптер в `main.go` из `sysinfo.Reader` и списка камер; поля, которых нет, не выдумываются (документируется подмножество).

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestStats -v`
Expected: PASS.

---

### Task 13: Reviews

**Files:**
- Create: `backend/internal/mqtt/reviews.go`
- Create: `backend/internal/mqtt/reviews_test.go`

**Interfaces:**
- Consumes: `Bridge.active`, `EventState`.
- Produces: `mqtt.ReviewMessage{Type string; Before, After ReviewState}` и `mqtt.ReviewState{ID, Camera string; StartTime float64; EndTime *float64; Severity string; Data ReviewData}`.

- [ ] **Step 1: Написать падающий тест**

```go
func TestReviewFollowsEvent(t *testing.T) {
    fake := &fakePublisher{}
    b := newTestBridge(fake, nil)
    b.PublishDetection(detection("id-1", "cam-1", time.Unix(100, 0)))
    b.OnClipSaved(camID, time.Unix(100, 0), time.Unix(95, 0), time.Unix(115, 0))
    got := fake.reviewTypes()
    if len(got) != 3 || got[0] != "new" || got[1] != "update" || got[2] != "end" { t.Fatalf("review types = %v", got) }
}
```

- [ ] **Step 2: Запустить и убедиться, что не компилируется**

Run: `go test ./internal/mqtt/ -run TestReview -v`
Expected: FAIL.

- [ ] **Step 3: Реализовать**

Один review на событие: `id` = `review-<event uuid>`, `camera` = slug, `start_time` события, `severity` = `alert` для совпадения со справочником или триггеров `face`/`plate`/`line`, иначе `detection`; `data.detections = [event id]`, `data.objects = [label]`. `new` при событии, `update` при клипе/подписи, `end` вместе с событием. Опубликовать `nvr/reviews` в тех же точках, что и `nvr/events`.

- [ ] **Step 4: Прогнать тесты**

Run: `go test ./internal/mqtt/ -run TestReview -v`
Expected: PASS.

---

### Task 14: Подключение в main.go, docker-compose, документация

**Files:**
- Modify: `backend/cmd/server/main.go`
- Modify: `docker-compose.yml` (env backend)
- Create: `docs/MQTT.md`

**Interfaces:**
- Consumes: всё выше.
- Produces: работающая подсистема при заданном `MQTT_URL`.

- [ ] **Step 1: Подключить в `main.go`**

После создания `webhookSvc` и до `if detSubscriber != nil`:

```go
// MQTT-шина для умного дома и внешних автоматизаций. Пустой адрес
// выключает её целиком: установка без брокера работает как раньше.
var mqttBridge *mqtt.Bridge
if cfg.MQTTURL != "" {
    mqttClient := mqtt.NewClient(mqtt.Options{
        URL: cfg.MQTTURL, TopicPrefix: cfg.MQTTTopicPrefix,
        ClientID: cfg.MQTTClientID, ControlEnabled: cfg.MQTTControlEnabled,
        StatsInterval: time.Duration(cfg.MQTTStatsInterval) * time.Second,
        AudioOffDelay: time.Duration(cfg.MQTTAudioOffDelay) * time.Second,
        EventTTL:      time.Duration(cfg.MQTTEventTTL) * time.Second,
    })
    mqttBridge = mqtt.NewBridge(mqttClient, mqtt.Deps{
        Hub: liveHub, Tracks: trackStore,
        Cameras: mqttCameraSource{repo: cameraRepo},
        Control: mqttControlSink{det: detectionSettingsRepo, audio: audioRepo, ptz: cameraSvc},
        History: mqttEventHistory{db: db},
        Stats:   mqttStatsSource{reader: sysReader, cameras: cameraRepo},
    })
    go mqttClient.Run(ctx)
    go mqttBridge.Run(ctx)
    detSubscriber.WithMQTT(mqttBridge)
}
```

В `recordingMgr.OnSaved` добавить вызов `mqttBridge.OnClipSaved(...)` с проверкой на nil.

- [ ] **Step 2: Адаптеры внизу `main.go`**

```go
type mqttCameraSource struct{ repo *postgres.CameraRepo }
func (a mqttCameraSource) Cameras(ctx context.Context) ([]mqtt.CameraInfo, error) { ... }

type mqttControlSink struct{ det *postgres.DetectionSettingsRepo; audio *postgres.AudioRepo; ptz *service.CameraService }
func (a mqttControlSink) SetDetectionEnabled(ctx context.Context, id uuid.UUID, on bool) error {
    _, err := a.det.Update(ctx, id, domain.UpdateDetectionSettingsRequest{Enabled: &on})
    return err
}
// остальные методы по тому же образцу; PTZ вызывает cameraSvc.PTZMove/PTZStop/PTZGotoPreset/PTZPresets

type mqttEventHistory struct{ db *pgxpool.Pool }
func (a mqttEventHistory) RecentEvents(ctx context.Context, since time.Time) ([]mqtt.PastEvent, error) {
    // SELECT id, camera_id, timestamp FROM detection_events WHERE timestamp >= $1 ORDER BY timestamp
}
func (a mqttEventHistory) EventClip(ctx context.Context, cam uuid.UUID, at time.Time) (time.Time, time.Time, bool, error) {
    // SELECT start_time, end_time FROM recordings WHERE camera_id=$1 AND start_time <= $2 AND end_time >= $2 ORDER BY end_time DESC LIMIT 1
}

type mqttStatsSource struct{ reader *sysinfo.Reader; cameras *postgres.CameraRepo }
```

- [ ] **Step 3: Переменные в `docker-compose.yml`**

```yaml
MQTT_URL: "${MQTT_URL:-}"
MQTT_TOPIC_PREFIX: "${MQTT_TOPIC_PREFIX:-nvr}"
MQTT_CONTROL_ENABLED: "${MQTT_CONTROL_ENABLED:-false}"
```

- [ ] **Step 4: Написать `docs/MQTT.md`**

Полная таблица тем, примеры `events`, схема `access`, таблица «нет аналога и почему», настройка брокера (`MQTT_URL`, префикс, управление), замечания про переименование камер и retained-топики (при переименовании старые темы нужно очистить: Bridge чистит их в пределах своего запуска, а после перезапуска старый slug уже неизвестен).

- [ ] **Step 5: Пересобрать и прогнать все тесты**

Run: `export PATH=/tmp/nvr-go-1000/go/bin:$PATH && cd backend && go build ./... && go test ./internal/mqtt/ ./internal/nats/ ./internal/config/`
Expected: PASS.

- [ ] **Step 6: Живая проверка на стенде (по возможности)**

Run: `mosquitto_sub -h 192.168.22.111 -t 'nvr/#' -v` при включённой детекции.
Expected: `nvr/available online`, `nvr/events` с `type: new`, счётчики по камерам. Если на стенде нет `mosquitto_sub`, проверка откладывается до владельца.
