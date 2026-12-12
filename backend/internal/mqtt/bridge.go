package mqtt

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/nats"
)

// Publisher отправляет готовое сообщение. Реализуется Client, в тестах —
// записью в память.
type Publisher interface {
	Publish(topic string, payload []byte, retain bool)
}

// CameraSource отдаёт список камер: имена для тем и состояние для статусов.
type CameraSource interface {
	Cameras(ctx context.Context) ([]CameraInfo, error)
}

// CameraSettings — состояние переключателей камеры, которое публикуется
// в state-топики и меняется set-топиками.
type CameraSettings struct {
	DetectionEnabled bool
	SaveSnapshots    bool
	RecordMode       string
	AudioDetect      bool
	MotionEvents     bool
	// ObjectClasses — классы, которые ищет детектор на камере. По ним
	// после перезапуска сбрасываются retained-счётчики прошлого процесса.
	ObjectClasses []string
}

// PTZPreset — пресет поворотной камеры.
type PTZPreset struct {
	Token string
	Name  string
}

// ControlSink меняет настройки камеры. Реализуется существующими сервисами
// и репозиториями; mqtt-пакет не знает ни про БД, ни про ONVIF.
type ControlSink interface {
	CameraSettings(ctx context.Context, cameraID uuid.UUID) (CameraSettings, error)
	SetDetectionEnabled(ctx context.Context, cameraID uuid.UUID, on bool) error
	SetRecordMode(ctx context.Context, cameraID uuid.UUID, mode string) error
	SetSaveSnapshots(ctx context.Context, cameraID uuid.UUID, on bool) error
	SetAudioDetection(ctx context.Context, cameraID uuid.UUID, on bool) error
	SetMotionEvents(ctx context.Context, cameraID uuid.UUID, on bool) error

	PTZMove(ctx context.Context, cameraID uuid.UUID, pan, tilt, zoom float64, durationMs int) error
	PTZStop(ctx context.Context, cameraID uuid.UUID) error
	PTZGotoPreset(ctx context.Context, cameraID uuid.UUID, token string) error
	PTZPresets(ctx context.Context, cameraID uuid.UUID) ([]PTZPreset, error)
	PTZTrackEnabled(ctx context.Context, cameraID uuid.UUID) (bool, error)
	PTZTrackActive(ctx context.Context, cameraID uuid.UUID) (bool, error)
	SetPTZTrackEnabled(ctx context.Context, cameraID uuid.UUID, on bool) error
}

// PastEvent — событие из базы для восстановления после перезапуска.
type PastEvent struct {
	ID       uuid.UUID
	CameraID uuid.UUID
	Time     time.Time
	// HasClip и ClipEnd заполнены, если событие попало в клип, снятый
	// по событию (непрерывная запись не считается).
	HasClip bool
	ClipEnd time.Time
}

// EventHistory читает недавние события и их клипы из архива.
type EventHistory interface {
	RecentEvents(ctx context.Context, since time.Time) ([]PastEvent, error)
}

// StatsSource собирает статистику сервера.
type StatsSource interface {
	Stats(ctx context.Context) map[string]any
}

// Deps — внешние зависимости Bridge. Любая может быть nil: подсистема
// должна переживать установку без СКУД, статистики или камер.
type Deps struct {
	Hub     *live.Hub
	Tracks  *live.TrackStore
	Cameras CameraSource
	Control ControlSink
	History EventHistory
	Stats   StatsSource
	// Sub принимает команды из MQTT. nil допустим: управление тогда
	// недоступно, а публикация работает.
	Sub Subscriber
}

// activeEvent — событие, которое ещё не закрыто.
type activeEvent struct {
	cameraID uuid.UUID
	started  time.Time
	trigger  string
	state    EventState
	review   ReviewState
	ended    bool
}

// Bridge переводит внутренние события NVR в MQTT-темы Frigate.
type Bridge struct {
	pub    Publisher
	opts   Options
	topics Topics
	deps   Deps

	mu sync.Mutex
	// slugs — сегменты тем по камерам. Кэш, а не источник истины:
	// обновляется из базы и переживает обращения к событиям.
	slugs  map[uuid.UUID]string
	active map[uuid.UUID]*activeEvent
	// counts и audio хранят опубликованное состояние, чтобы не забивать
	// брокер повторами: кадры приходят несколько раз в секунду.
	counts map[string]*cameraCounters
	audio  map[string]map[string]*time.Timer
	// seen — retained-топики, опубликованные нами в этом запуске. Нужны,
	// чтобы при переименовании камеры очистить старые, а не оставить
	// в брокере вечно «живой» счётчик.
	seen map[string]struct{}
	// audioMu сериализует состояние звуковых таймеров: их колбэки работают
	// в отдельных горутинах и иначе могли бы погасить «all» после того,
	// как другое событие уже зажгло его снова.
	audioMu sync.Mutex
	// motion и motionMu — то же для индикатора движения.
	motion   map[string]*time.Timer
	motionMu sync.Mutex
}

// NewBridge собирает мост. opts повторяют настройки клиента.
func NewBridge(pub Publisher, opts Options, deps Deps) *Bridge {
	opts = opts.withDefaults()
	return &Bridge{
		pub:    pub,
		opts:   opts,
		topics: NewTopics(opts.TopicPrefix),
		deps:   deps,
		slugs:  make(map[uuid.UUID]string),
		active: make(map[uuid.UUID]*activeEvent),
		counts: make(map[string]*cameraCounters),
		audio:  make(map[string]map[string]*time.Timer),
		motion: make(map[string]*time.Timer),
		seen:   make(map[string]struct{}),
	}
}

// Run обслуживает подписки и периодические публикации до отмены ctx.
func (b *Bridge) Run(ctx context.Context) {
	b.refreshCameras(ctx)
	b.reconcile(ctx, time.Now())
	b.subscribeCommands()

	// Второй проход после grace-периода: события, которые при старте были
	// слишком свежими для закрытия, к этому моменту уже можно закрыть.
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(reconcileGrace):
			b.reconcile(ctx, time.Now())
		}
	}()

	if b.deps.Hub != nil {
		sub := b.deps.Hub.Subscribe()
		defer sub.Close()
		go b.consumeHub(ctx, sub)
	}

	stateTick := time.NewTicker(time.Second)
	defer stateTick.Stop()
	cameraTick := time.NewTicker(time.Minute)
	defer cameraTick.Stop()
	statsTick := time.NewTicker(b.opts.StatsInterval)
	defer statsTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-stateTick.C:
			b.updateCounts(now)
			b.expire(now)
		case <-cameraTick.C:
			b.refreshCameras(ctx)
		case <-statsTick.C:
			b.publishStats(ctx)
		}
	}
}

// refreshCameras перечитывает камеры из базы и перепубликует их состояние.
func (b *Bridge) refreshCameras(ctx context.Context) {
	if b.deps.Cameras == nil {
		return
	}
	cams, err := b.deps.Cameras.Cameras(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("mqtt: не удалось прочитать камеры")
		return
	}
	slugs := CameraSlugs(cams)

	b.mu.Lock()
	old := b.slugs
	b.slugs = slugs
	var stale []string
	for id, oldSlug := range old {
		newSlug, ok := slugs[id]
		if !ok || newSlug != oldSlug {
			stale = append(stale, oldSlug)
		}
	}
	b.mu.Unlock()

	// Чистим и переименованные, и удалённые: иначе retained-счётчики
	// остались бы в брокере навсегда и HA показывал бы живую камеру,
	// которой уже нет.
	for _, slug := range stale {
		b.clearCameraTopics(slug)
	}
	b.publishStatuses(ctx)
}

// PublishDetection принимает сохранённое событие детекции.
func (b *Bridge) PublishDetection(ev nats.MQTTDetectionEvent) {
	b.mu.Lock()
	slug, ok := b.slugs[ev.CameraID]
	if !ok {
		slug = CameraSlug(ev.CameraName, ev.CameraID)
		b.slugs[ev.CameraID] = slug
	}
	b.mu.Unlock()

	// Движение — не объект: у Frigate оно не попадает в events и reviews,
	// только в топик камеры. Наш детектор сохраняет движение событием
	// класса motion, поэтому отсекаем его здесь, а не в потребителе.
	if ev.ObjectClass == "motion" {
		b.publishMotion(slug)
		return
	}

	state := EventFromDetection(ev, slug)
	rec := &activeEvent{
		cameraID: ev.CameraID,
		started:  ev.Time,
		trigger:  ev.TriggerType,
		state:    state,
	}
	rec.review = newReviewState(rec, ev.MatchedName)
	b.mu.Lock()
	b.active[ev.ID] = rec
	b.mu.Unlock()

	b.publishEvent("new", state, state)
	b.publishReview("new", ReviewState{}, rec.review)
	b.publishTrackedMatches(ev, slug)
	b.publishSnapshot(ev, slug)
}

// OnClipSaved закрывает событие, по которому сохранён клип.
//
// Сопоставление по камере и точному времени: SavedClip не несёт id события.
// Если в ту же секунду было несколько событий (человек и машина), клип
// относится ко всем — лучше закрыть лишнее, чем оставить «живое» навсегда.
func (b *Bridge) OnClipSaved(cameraID uuid.UUID, eventTime, clipStart, clipEnd time.Time) {
	target := unixSeconds(eventTime)
	end := unixSeconds(clipEnd)

	b.mu.Lock()
	type pending struct {
		before, withClip, ended EventState
		rb, ru, re              ReviewState
	}
	var out []pending
	for id, rec := range b.active {
		if rec.ended || rec.cameraID != cameraID {
			continue
		}
		if math.Abs(rec.state.StartTime-target) > 1 {
			continue
		}
		before := rec.state
		withClip := before
		withClip.HasClip = true

		ended := withClip
		ended.EndTime = &end
		ended.Active = false

		rb := rec.review
		ru := rb
		re := ru
		re.EndTime = &end

		rec.ended = true
		delete(b.active, id)
		out = append(out, pending{before, withClip, ended, rb, ru, re})
	}
	b.mu.Unlock()

	for _, p := range out {
		b.publishEvent("update", p.before, p.withClip)
		b.publishEvent("end", p.withClip, p.ended)
		b.publishReview("update", p.rb, p.ru)
		b.publishReview("end", p.ru, p.re)
	}
}

// expire закрывает события, для которых клип так и не пришёл.
//
// Без этого выключенная запись оставляла бы событие «живым» навсегда, и
// автоматизация, повешенная на состояние, не вернулась бы в исходное.
func (b *Bridge) expire(now time.Time) {
	b.mu.Lock()
	type pending struct {
		before, ended EventState
		rb, re        ReviewState
	}
	var out []pending
	for id, rec := range b.active {
		if rec.ended || now.Sub(rec.started) <= b.opts.EventTTL {
			continue
		}
		before := rec.state
		ended := before
		end := before.StartTime
		ended.EndTime = &end
		ended.Active = false

		rb := rec.review
		re := rb
		re.EndTime = &end

		rec.ended = true
		delete(b.active, id)
		out = append(out, pending{before, ended, rb, re})
	}
	b.mu.Unlock()

	for _, p := range out {
		b.publishEvent("end", p.before, p.ended)
		b.publishReview("end", p.rb, p.re)
	}
}

// reconcileGrace защищает только что пришедшие события: они могут быть уже
// в базе, но их new ещё в очереди, и end раньше new потерял бы событие.
const reconcileGrace = 10 * time.Second

// reconcile закрывает события, пережившие перезапуск процесса.
//
// Память Bridge теряется при рестарте, а автоматизация, получившая new,
// осталась бы в состоянии «событие идёт». Повторный end для давно закрытого
// события безвреден: потребители сопоставляют по id.
func (b *Bridge) reconcile(ctx context.Context, now time.Time) {
	if b.deps.History == nil {
		return
	}
	past, err := b.deps.History.RecentEvents(ctx, now.Add(-b.opts.EventTTL))
	if err != nil {
		log.Warn().Err(err).Msg("mqtt: не удалось прочитать недавние события")
		return
	}
	for _, pe := range past {
		if now.Sub(pe.Time) < reconcileGrace {
			continue
		}
		b.mu.Lock()
		_, stillActive := b.active[pe.ID]
		slug := b.slugs[pe.CameraID]
		b.mu.Unlock()
		if stillActive {
			continue
		}
		if slug == "" {
			slug = CameraSlug("", pe.CameraID)
		}
		end := unixSeconds(pe.Time)
		state := EventState{
			ID: pe.ID.String(), Camera: slug, CameraID: pe.CameraID.String(),
			StartTime: end, EndTime: &end, Active: false,
			Attributes: map[string]any{}, CurrentZones: []string{}, EnteredZones: []string{},
		}
		if pe.HasClip && !pe.ClipEnd.IsZero() {
			state.HasClip = true
			e := unixSeconds(pe.ClipEnd)
			state.EndTime = &e
		}
		b.publishEvent("end", state, state)

		// Review открывается вместе с событием, значит после перезапуска
		// его тоже надо закрыть: id детерминированный, состояние не нужно.
		reviewEnd := *state.EndTime
		review := ReviewState{
			ID: "review-" + pe.ID.String(), Camera: slug,
			StartTime: end, EndTime: &reviewEnd,
		}
		b.publishReview("end", review, review)
	}
}

// RepublishState заново публикует retained-состояние после подключения.
//
// Брокер мог перезапуститься и потерять retained-значения, а сообщения,
// не доставленные во время обрыва, отбрасываются. Состояние камер,
// счётчики, активные звуки и движение восстанавливаются из памяти моста;
// события при этом остаются с доставкой «не более одного раза» — их
// закрывает reconcile при следующем старте.
func (b *Bridge) RepublishState() {
	ctx := context.Background()
	b.publishStatuses(ctx)

	b.mu.Lock()
	counts := make(map[string]map[string]int, len(b.counts))
	for slug, cc := range b.counts {
		cp := make(map[string]int, len(cc.classes)+1)
		for class, n := range cc.classes {
			cp[class] = n
		}
		cp["all"] = cc.total
		counts[slug] = cp
	}
	b.mu.Unlock()
	for slug, classes := range counts {
		for class, n := range classes {
			payload := []byte(strconv.Itoa(n))
			b.publishRetained(b.topics.Object(slug, class), payload)
			b.publishRetained(b.topics.ObjectActive(slug, class), payload)
		}
	}

	b.audioMu.Lock()
	type audioKey struct{ slug, class string }
	var audioOn []audioKey
	for slug, types := range b.audio {
		for class := range types {
			audioOn = append(audioOn, audioKey{slug, class})
		}
	}
	b.audioMu.Unlock()
	for _, k := range audioOn {
		b.publishRetained(b.topics.AudioType(k.slug, k.class), []byte("ON"))
		b.publishRetained(b.topics.AudioType(k.slug, "all"), []byte("ON"))
	}

	b.motionMu.Lock()
	var motionOn []string
	for slug := range b.motion {
		motionOn = append(motionOn, slug)
	}
	b.motionMu.Unlock()
	for _, slug := range motionOn {
		b.publishRetained(b.topics.Motion(slug), []byte("ON"))
	}
}

// publishEvent отправляет конверт nvr/events.
func (b *Bridge) publishEvent(kind string, before, after EventState) {
	payload, err := json.Marshal(NewEventMessage(kind, before, after))
	if err != nil {
		log.Warn().Err(err).Msg("mqtt: событие не собрано")
		return
	}
	b.pub.Publish(b.topics.Events(), payload, false)
}

// publishTracked отправляет обновление в nvr/tracked_object_update.
func (b *Bridge) publishTracked(v map[string]any) {
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.pub.Publish(b.topics.TrackedObjectUpdate(), payload, false)
}

// publishTrackedMatches сообщает о совпадении лица или номера.
func (b *Bridge) publishTrackedMatches(ev nats.MQTTDetectionEvent, slug string) {
	ts := unixSeconds(ev.Time)
	if ev.TriggerType == "face" && ev.MatchedName != "" {
		b.publishTracked(map[string]any{
			"type": "face", "id": ev.ID.String(), "name": ev.MatchedName,
			"score": nil, "camera": slug, "timestamp": ts,
		})
	}
	if ev.PlateText != "" {
		b.publishTracked(map[string]any{
			"type": "lpr", "id": ev.ID.String(), "name": ev.MatchedName,
			"plate": ev.PlateText, "score": nil, "camera": slug, "timestamp": ts,
		})
	}
}

// publishRetained публикует retained-сообщение и запоминает тему.
func (b *Bridge) publishRetained(topic string, payload []byte) {
	b.pub.Publish(topic, payload, true)
	b.mu.Lock()
	b.seen[topic] = struct{}{}
	b.mu.Unlock()
}

// PublishSecurityMode сообщает текущий режим охраны.
//
// Сервер только публикует состояние: что включить в ответ — свет, сирену,
// уведомление — решают автоматизации Home Assistant. Обратных команд нет.
func (b *Bridge) PublishSecurityMode(code, name, level string) {
	if b == nil || b.pub == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"mode":  code,
		"name":  name,
		"level": level,
	})
	if err != nil {
		return
	}
	b.publishRetained(b.topics.SecurityMode(), payload)
}

// clearCameraTopics очищает retained-темы камеры, которая переименована
// или удалена, и останавливает её таймеры.
func (b *Bridge) clearCameraTopics(slug string) {
	prefix := b.topics.Camera(slug) + "/"
	b.mu.Lock()
	var topics []string
	for topic := range b.seen {
		if strings.HasPrefix(topic, prefix) {
			topics = append(topics, topic)
			delete(b.seen, topic)
		}
	}
	delete(b.counts, slug)
	b.mu.Unlock()

	b.audioMu.Lock()
	for _, timer := range b.audio[slug] {
		timer.Stop()
	}
	delete(b.audio, slug)
	b.audioMu.Unlock()

	b.motionMu.Lock()
	if timer := b.motion[slug]; timer != nil {
		timer.Stop()
		delete(b.motion, slug)
	}
	b.motionMu.Unlock()

	for _, topic := range topics {
		b.pub.Publish(topic, nil, true)
	}
}
