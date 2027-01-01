package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
	natspkg "github.com/nvr/backend/internal/nats"
	"github.com/nvr/backend/internal/notify"
	"github.com/nvr/backend/internal/textsearch"
	"github.com/rs/zerolog/log"
)

// SecurityRuleEngine выполняет правила охраны на событиях.
//
// Зачем отдельный движок, а не проверки в подписчике событий. Правила —
// это данные: их заводят и правят из интерфейса, не трогая код. Движок
// держит их в памяти и отвечает на событие, как watcher отвечает на
// подписки, — но делает действия, а не отправляет сообщение человеку.
type SecurityRuleEngine struct {
	db       *pgxpool.Pool
	security *SecurityService

	// Действия. Любое поле может быть nil: установка без динамиков или без
	// карты работает, просто часть действий не выполняется.
	speak    *SpeakService
	recorder *RecordingManager
	// ptz — переход камеры в пресет. Функция, а не сервис камер: движку
	// правил нужен один вызов, а не весь набор управления камерами.
	ptz      func(ctx context.Context, cameraID uuid.UUID, preset string) error
	notifier interface {
		Notify(ctx context.Context, ev notify.Event)
	}
	// openDoor — открыть дверь контроллера СКУД. Функция, а не сервис
	// доступа: правила должны собираться в тестах без контроллеров.
	openDoor func(ctx context.Context, controllerID uuid.UUID, doorID string) error
	// haCall — вызвать действие Home Assistant для сущности. Адрес и токен
	// знает служба Home Assistant, правила — только сущность.
	haCall func(ctx context.Context, entityID, action string) error

	mu       sync.RWMutex
	rules    []domain.SecurityRule
	loadedAt time.Time
	// cooldowns — время последнего срабатывания по ключу «правило|камера».
	cooldownsMu sync.Mutex
	cooldowns   map[string]time.Time
	// plateCooldowns — то же по ключу «правило|номер»: один проезд даёт
	// несколько чтений номера, и действовать на каждое нельзя (таблица
	// отдельная, чтобы пауза по номеру не зависела от паузы по камере).
	plateCooldowns map[string]time.Time
	// grants — момент последнего законного открытия двери по ключу
	// «контроллер|дверь». Нужен условию «дверь открыта без прохода»:
	// собственную память, а не запрос в журнал, потому что контроллеры
	// присылают взлом двери иногда раньше, чем сервер успевает записать
	// событие прохода.
	grantsMu sync.Mutex
	grants   map[string]time.Time
	// recent — ключи уже отработанных событий: одно физическое событие
	// рассылается по всем камерам источника, и правило не должно
	// срабатывать столько раз, сколько камер.
	recentMu sync.Mutex
	recent   map[string]time.Time
	// rejects — кольцо последних пропусков сценариев: события, которые
	// подходили правилу, но отсеклись порогом или паузой. Отвечает на
	// «лицо распознали, почему сценарий не сработал» без чтения логов.
	rejectsMu sync.Mutex
	rejects   []domain.SecurityRuleReject
	// faceSeen — когда на камере видели известное лицо: ключи
	// «camera|<камера>» и «user|<камера>|<пользователь>». Нужно условию
	// «и владельца в кадре» (require_face_sec): голос можно записать, и
	// дверь по одному голосу доверять нельзя. Память, а не запрос в журнал:
	// окно измерения — секунды, и событие лица приходит раньше голоса.
	faceMu   sync.Mutex
	faceSeen map[string]time.Time
}

// ruleRejectKeep — сколько последних пропусков держим в памяти. Пропуск
// относится к конкретному событию, которое уже не вернуть, поэтому кольца
// на двести записей хватает: разбор всегда идёт по свежим.
const ruleRejectKeep = 200

// doorGrantWindow — сколько секунд после прохода открытие двери считается
// законным. Взлом приходит сразу после прохода, а бытовое «придержал
// дверь» — в пределах полуминуты; больший интервал прятал бы взлом.
const doorGrantWindow = 30 * time.Second

// NewSecurityRuleEngine создаёт движок правил.
func NewSecurityRuleEngine(db *pgxpool.Pool, security *SecurityService) *SecurityRuleEngine {
	return &SecurityRuleEngine{
		db:             db,
		security:       security,
		cooldowns:      make(map[string]time.Time),
		plateCooldowns: make(map[string]time.Time),
		grants:         make(map[string]time.Time),
		recent:         make(map[string]time.Time),
		faceSeen:       make(map[string]time.Time),
	}
}

// WithDoorOpener подключает открытие двери СКУД — действие правил по номеру
// и по другим событиям.
func (e *SecurityRuleEngine) WithDoorOpener(fn func(ctx context.Context, controllerID uuid.UUID, doorID string) error) *SecurityRuleEngine {
	e.openDoor = fn
	return e
}

// WithHomeAssistant подключает вызов действий Home Assistant (реле ворот,
// кнопки, сценарии).
func (e *SecurityRuleEngine) WithHomeAssistant(fn func(ctx context.Context, entityID, action string) error) *SecurityRuleEngine {
	e.haCall = fn
	return e
}

// WithActions подключает исполнителей действий.
func (e *SecurityRuleEngine) WithActions(speak *SpeakService, recorder *RecordingManager,
	ptz func(ctx context.Context, cameraID uuid.UUID, preset string) error,
	notifier interface {
		Notify(ctx context.Context, ev notify.Event)
	}) *SecurityRuleEngine {
	e.speak = speak
	e.recorder = recorder
	e.ptz = ptz
	e.notifier = notifier
	return e
}

// reload перечитывает правила, если кэш устарел.
func (e *SecurityRuleEngine) reload(ctx context.Context) {
	e.mu.RLock()
	fresh := time.Since(e.loadedAt) < 15*time.Second
	e.mu.RUnlock()
	if fresh {
		return
	}

	rules, err := e.List(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("охрана: не удалось прочитать правила")
		return
	}
	e.mu.Lock()
	e.rules = rules
	e.loadedAt = time.Now()
	e.mu.Unlock()
}

// List возвращает все правила.
func (e *SecurityRuleEngine) List(ctx context.Context) ([]domain.SecurityRule, error) {
	if e == nil || e.db == nil {
		return nil, nil
	}
	rows, err := e.db.Query(ctx, `
		SELECT id, name, mode_codes, zone_ids, source, object_classes,
		       match_types, plate_patterns, speech_patterns, plate_cooldown_sec, any_mode,
		       camera_ids, colors, directions, user_ids, face_ids, weekdays, time_from, time_to,
		       min_similarity, min_confidence, require_face_sec,
		       min_speed_kmh, max_speed_kmh,
		       actions, cooldown_sec, active, created_at,
		       triggered_count, last_triggered_at, last_trigger_detail
		FROM security_rules ORDER BY active DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecurityRule, 0, 8)
	for rows.Next() {
		var r domain.SecurityRule
		var actionsRaw []byte
		if err := rows.Scan(&r.ID, &r.Name, &r.ModeCodes, &r.ZoneIDs, &r.Source,
			&r.ObjectClasses, &r.MatchTypes, &r.PlatePatterns, &r.SpeechPatterns, &r.PlateCooldownSec,
			&r.AnyMode, &r.CameraIDs, &r.Colors, &r.Directions, &r.UserIDs,
			&r.FaceIDs, &r.Weekdays, &r.TimeFrom, &r.TimeTo,
			&r.MinSimilarity, &r.MinConfidence, &r.RequireFaceSec,
			&r.MinSpeedKMH, &r.MaxSpeedKMH,
			&actionsRaw, &r.CooldownSec,
			&r.Active, &r.CreatedAt,
			&r.TriggeredCount, &r.LastTriggeredAt, &r.LastTriggerDetail); err != nil {
			return nil, err
		}
		if len(actionsRaw) > 0 {
			if err := json.Unmarshal(actionsRaw, &r.Actions); err != nil {
				return nil, fmt.Errorf("разбор действий правила %q: %w", r.Name, err)
			}
		}
		if r.ModeCodes == nil {
			r.ModeCodes = []string{}
		}
		if r.ZoneIDs == nil {
			r.ZoneIDs = []uuid.UUID{}
		}
		if r.ObjectClasses == nil {
			r.ObjectClasses = []string{}
		}
		if r.MatchTypes == nil {
			r.MatchTypes = []string{}
		}
		if r.PlatePatterns == nil {
			r.PlatePatterns = []string{}
		}
		if r.SpeechPatterns == nil {
			r.SpeechPatterns = []string{}
		}
		if r.CameraIDs == nil {
			r.CameraIDs = []uuid.UUID{}
		}
		if r.Colors == nil {
			r.Colors = []string{}
		}
		if r.Directions == nil {
			r.Directions = []string{}
		}
		if r.UserIDs == nil {
			r.UserIDs = []uuid.UUID{}
		}
		if r.FaceIDs == nil {
			r.FaceIDs = []uuid.UUID{}
		}
		if r.Weekdays == nil {
			r.Weekdays = []int{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveRule создаёт или обновляет правило.
func (e *SecurityRuleEngine) SaveRule(ctx context.Context, id uuid.UUID, rule domain.SecurityRule) (domain.SecurityRule, error) {
	if rule.Name == "" {
		return domain.SecurityRule{}, fmt.Errorf("у правила должно быть название")
	}
	switch rule.Source {
	case "", "detection", "acs", "external", "speech":
	default:
		return domain.SecurityRule{}, fmt.Errorf("неизвестный источник события %q", rule.Source)
	}
	if rule.Source == "" {
		rule.Source = "detection"
	}
	if rule.CooldownSec < 0 {
		rule.CooldownSec = 0
	}
	// Похожесть и уверенность — доли от единицы. Значение вне диапазона
	// не отсекаем молча в ноль: опечатка «50» вместо «0.5» иначе тихо
	// выключила бы условие, и сценарий снова открывал бы дверь кому угодно.
	if rule.MinSimilarity < 0 || rule.MinSimilarity > 1 {
		return domain.SecurityRule{}, fmt.Errorf("уверенность совпадения задаётся долей 0..1, а не процентами")
	}
	if rule.MinConfidence < 0 || rule.MinConfidence > 1 {
		return domain.SecurityRule{}, fmt.Errorf("уверенность детекции задаётся долей 0..1, а не процентами")
	}
	if rule.ModeCodes == nil {
		rule.ModeCodes = []string{}
	}
	if rule.ZoneIDs == nil {
		rule.ZoneIDs = []uuid.UUID{}
	}
	if rule.ObjectClasses == nil {
		rule.ObjectClasses = []string{}
	}
	if rule.MatchTypes == nil {
		rule.MatchTypes = []string{}
	}
	// Номера и шаблоны приводим к одному виду сразу: OCR пишет латиницей,
	// человек вводит кириллицей, и без приведения условие не совпало бы.
	// Пустые после чистки элементы выбрасываем, чтобы «лишняя запятая» не
	// превращалась в шаблон, который никогда не сработает.
	patterns := make([]string, 0, len(rule.PlatePatterns))
	for _, p := range rule.PlatePatterns {
		if n := textsearch.PlateNorm(p); n != "" {
			patterns = append(patterns, n)
		}
	}
	rule.PlatePatterns = patterns
	// Шаблоны слов: пустые и без букв выбрасываем — условие «фраза содержит
	// пустоту» иначе срабатывало бы на любую речь. Дубли убираем: две
	// одинаковые фразы в списке — это опечатка, а не два условия.
	speech := make([]string, 0, len(rule.SpeechPatterns))
	for _, p := range rule.SpeechPatterns {
		v := strings.TrimSpace(p)
		if v == "" || len(textsearch.PhraseTokens(v)) == 0 || containsStr(speech, v) {
			continue
		}
		speech = append(speech, v)
	}
	rule.SpeechPatterns = speech
	// Подтверждение лицом: окно в секундах. Слишком большое окно — это уже
	// не подтверждение, а «лицо когда-нибудь было»: ограничиваем минутой.
	if rule.RequireFaceSec < 0 {
		rule.RequireFaceSec = 0
	}
	if rule.RequireFaceSec > 60 {
		rule.RequireFaceSec = 60
	}
	// Скорость: отрицательной не бывает, а больше 400 км/ч по дворовой
	// камере — явно не порог, а опечатка в поле («600» вместо «60»).
	// Молча обрезать нельзя: тогда сценарий выглядит работающим, но не
	// срабатывает ни на чём.
	if rule.MinSpeedKMH < 0 || rule.MaxSpeedKMH < 0 {
		return domain.SecurityRule{}, fmt.Errorf("скорость задаётся числом больше нуля")
	}
	if rule.MinSpeedKMH > 400 || rule.MaxSpeedKMH > 400 {
		return domain.SecurityRule{}, fmt.Errorf("порог скорости — до 400 км/ч")
	}
	if rule.MaxSpeedKMH > 0 && rule.MinSpeedKMH > rule.MaxSpeedKMH {
		return domain.SecurityRule{}, fmt.Errorf("нижний порог скорости больше верхнего")
	}
	if rule.PlateCooldownSec < 0 {
		rule.PlateCooldownSec = 0
	}
	// Цвета и дни недели — к одному виду: цвет детектор пишет строчными
	// латинскими, а день недели вне диапазона 0–6 никогда не совпадёт с
	// настоящим днём и молча отключил бы сценарий.
	colors := make([]string, 0, len(rule.Colors))
	for _, c := range rule.Colors {
		if v := strings.ToLower(strings.TrimSpace(c)); v != "" {
			colors = append(colors, v)
		}
	}
	rule.Colors = colors
	if rule.CameraIDs == nil {
		rule.CameraIDs = []uuid.UUID{}
	}
	rule.Directions = normalizeDirections(rule.Directions)
	if rule.UserIDs == nil {
		rule.UserIDs = []uuid.UUID{}
	}
	rule.FaceIDs = normalizeUUIDs(rule.FaceIDs)
	days := make([]int, 0, len(rule.Weekdays))
	for _, d := range rule.Weekdays {
		if d >= 0 && d <= 6 && !containsInt(days, d) {
			days = append(days, d)
		}
	}
	rule.Weekdays = days
	if rule.TimeFrom != "" {
		v, err := normalizeHHMM(strings.TrimSpace(rule.TimeFrom))
		if err != nil {
			return domain.SecurityRule{}, fmt.Errorf("начало окна: %w", err)
		}
		rule.TimeFrom = v
	}
	if rule.TimeTo != "" {
		v, err := normalizeHHMM(strings.TrimSpace(rule.TimeTo))
		if err != nil {
			return domain.SecurityRule{}, fmt.Errorf("конец окна: %w", err)
		}
		rule.TimeTo = v
	}
	if (rule.TimeFrom == "") != (rule.TimeTo == "") {
		return domain.SecurityRule{}, fmt.Errorf("окно времени задайте целиком: и начало, и конец")
	}
	if err := validateRuleActions(rule.Actions); err != nil {
		return domain.SecurityRule{}, err
	}
	if err := normalizeNotifyAction(rule.Actions.Notify); err != nil {
		return domain.SecurityRule{}, err
	}

	actions, err := json.Marshal(rule.Actions)
	if err != nil {
		return domain.SecurityRule{}, err
	}

	if id == uuid.Nil {
		err = e.db.QueryRow(ctx, `
			INSERT INTO security_rules
				(name, mode_codes, zone_ids, source, object_classes, match_types,
				 plate_patterns, plate_cooldown_sec, any_mode,
				 camera_ids, colors, weekdays, time_from, time_to,
				 actions, cooldown_sec, active, directions, user_ids, face_ids,
				 min_similarity, min_confidence, speech_patterns, require_face_sec,
				 min_speed_kmh, max_speed_kmh)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
			        $15::jsonb, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26)
			RETURNING id, created_at`,
			rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, rule.PlatePatterns,
			rule.PlateCooldownSec, rule.AnyMode,
			rule.CameraIDs, rule.Colors, rule.Weekdays, rule.TimeFrom, rule.TimeTo,
			actions, rule.CooldownSec, rule.Active,
			rule.Directions, rule.UserIDs, rule.FaceIDs,
			rule.MinSimilarity, rule.MinConfidence, rule.SpeechPatterns,
			rule.RequireFaceSec, rule.MinSpeedKMH, rule.MaxSpeedKMH).Scan(&rule.ID, &rule.CreatedAt)
		if err != nil {
			return domain.SecurityRule{}, err
		}
	} else {
		_, err = e.db.Exec(ctx, `
			UPDATE security_rules
			SET name = $2, mode_codes = $3, zone_ids = $4, source = $5,
			    object_classes = $6, match_types = $7,
			    plate_patterns = $8, plate_cooldown_sec = $9, any_mode = $10,
			    camera_ids = $11, colors = $12, weekdays = $13,
			    time_from = $14, time_to = $15,
			    actions = $16::jsonb, cooldown_sec = $17, active = $18,
			    directions = $19, user_ids = $20, face_ids = $21,
			    min_similarity = $22, min_confidence = $23,
			    speech_patterns = $24, require_face_sec = $25,
			    min_speed_kmh = $26, max_speed_kmh = $27
			WHERE id = $1`,
			id, rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, rule.PlatePatterns,
			rule.PlateCooldownSec, rule.AnyMode,
			rule.CameraIDs, rule.Colors, rule.Weekdays, rule.TimeFrom, rule.TimeTo,
			actions, rule.CooldownSec, rule.Active,
			rule.Directions, rule.UserIDs, rule.FaceIDs,
			rule.MinSimilarity, rule.MinConfidence, rule.SpeechPatterns,
			rule.RequireFaceSec, rule.MinSpeedKMH, rule.MaxSpeedKMH)
		if err != nil {
			return domain.SecurityRule{}, err
		}
		rule.ID = id
	}

	e.invalidate()
	return rule, nil
}

// normalizeDirections приводит направления пересечения линии к известным
// значениям: forward и backward.
//
// Отсеиваем неизвестное здесь, а не на срабатывании: опечатка в условии
// сделала бы его невыполнимым молча — сценарий выглядел бы включённым и
// не срабатывал бы никогда. Пустой список значит «направление любое».
func normalizeDirections(items []string) []string {
	out := make([]string, 0, len(items))
	for _, d := range items {
		v := strings.ToLower(strings.TrimSpace(d))
		if (v == "forward" || v == "backward") && !containsStr(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// normalizeUUIDs убирает повторы и пустые значения из списка ссылок.
//
// Идентификатор в условии не влияет на работу дважды, а мусор и нулевой
// uuid только удлиняют правило в базе. Пустой список — условие не задано.
func normalizeUUIDs(items []uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(items))
	for _, id := range items {
		if id == uuid.Nil {
			continue
		}
		found := false
		for _, have := range out {
			if have == id {
				found = true
				break
			}
		}
		if !found {
			out = append(out, id)
		}
	}
	return out
}

// rulePlaceholders — значения подстановок для фразы и текста уведомления.
//
// Общие для озвучки и уведомления: оператор пишет «{name|гость} у ворот» и
// ждёт имени в обоих местах, а расхождение наборов было бы загадкой.
func rulePlaceholders(ev ruleEvent) map[string]string {
	card := ""
	if ev.ACS != nil {
		card = ev.ACS.CardNumber
	}
	// Скорость — числом без единиц: единицы оператор пишет в шаблоне сам
	// («{speed} км/ч»), иначе в тексте вышло бы «73 км/ч км/ч». Пусто,
	// если замер не производился.
	speed := ""
	if ev.SpeedKMH > 0 {
		speed = fmt.Sprintf("%.0f", ev.SpeedKMH)
	}
	return map[string]string{
		"camera": ev.CameraName,
		"object": ev.ObjectClass,
		"name":   ev.MatchedName,
		"user":   ev.MatchedUserName,
		"card":   card,
		"plate":  ev.PlateText,
		"speed":  speed,
		"time":   ev.Time.Format("15:04"),
		"detail": ev.TriggerDetail,
	}
}

// normalizeNotifyAction приводит настройки уведомления к допустимым значениям.
//
// Каналы и вложение — закрытые списки, и опечатка в них («telegramm»,
// «video») иначе молча означала бы «ничего не отправить» или «вложение как
// в канале»: оператор искал бы причину в журнале каналов, где её нет.
func normalizeNotifyAction(a *domain.SecurityNotifyAction) error {
	if a == nil {
		return nil
	}
	a.Detail = strings.TrimSpace(a.Detail)

	channels := make([]string, 0, len(a.Channels))
	for _, raw := range a.Channels {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		switch v {
		case domain.NotifyChannelTelegram, domain.NotifyChannelMax, domain.NotifyChannelPush:
		default:
			return fmt.Errorf("неизвестный канал уведомления %q: telegram, max или push", raw)
		}
		if !containsStr(channels, v) {
			channels = append(channels, v)
		}
	}
	a.Channels = channels

	switch v := strings.ToLower(strings.TrimSpace(a.Attachment)); v {
	case "", domain.NotifyAttachText, domain.NotifyAttachSnapshot,
		domain.NotifyAttachClip, domain.NotifyAttachAudio:
		a.Attachment = v
	default:
		return fmt.Errorf("неизвестное вложение уведомления %q: text, snapshot, clip или audio", a.Attachment)
	}
	return nil
}

// containsInt сообщает, есть ли значение в списке целых.
func containsInt(items []int, v int) bool {
	for _, item := range items {
		if item == v {
			return true
		}
	}
	return false
}

// validateRuleActions проверяет действия правила до сохранения.
//
// Ловим здесь, а не на срабатывании: правило с пустым адресом вебхука или
// дверью без контроллера выглядело бы рабочим, но не делало бы ничего —
// а оператор узнал бы об этом в самый неподходящий момент.
func validateRuleActions(act domain.SecurityActions) error {
	if act.OpenDoor != nil {
		if act.OpenDoor.ControllerID == uuid.Nil {
			return fmt.Errorf("для открытия двери выберите контроллер СКУД")
		}
		if strings.TrimSpace(act.OpenDoor.DoorID) == "" {
			return fmt.Errorf("для открытия двери укажите номер двери")
		}
	}
	if act.HTTP != nil {
		url := strings.TrimSpace(act.HTTP.URL)
		if url == "" {
			return fmt.Errorf("для HTTP-действия укажите адрес")
		}
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return fmt.Errorf("адрес HTTP-действия должен начинаться с http:// или https://")
		}
		switch strings.ToUpper(strings.TrimSpace(act.HTTP.Method)) {
		case "", "GET", "POST", "PUT", "PATCH":
		default:
			return fmt.Errorf("метод HTTP-действия не поддерживается: %q", act.HTTP.Method)
		}
	}
	if act.HomeAssistant != nil {
		if _, _, err := homeAssistantServiceFor(act.HomeAssistant.EntityID, act.HomeAssistant.Action); err != nil {
			return fmt.Errorf("Home Assistant: %w", err)
		}
	}
	return nil
}

// DeleteRule удаляет правило.
func (e *SecurityRuleEngine) DeleteRule(ctx context.Context, id uuid.UUID) error {
	if _, err := e.db.Exec(ctx, `DELETE FROM security_rules WHERE id = $1`, id); err != nil {
		return err
	}
	e.invalidate()
	return nil
}

func (e *SecurityRuleEngine) invalidate() {
	e.mu.Lock()
	e.loadedAt = time.Time{}
	e.mu.Unlock()
}

// Observe выполняет правила на событии.
//
// Вызывается из подписчика событий после сохранения и после задач
// наблюдения: правило реагирует на уже записанное событие. Ошибки действий
// логируются и не прерывают обработку — одно сломанное действие не должно
// отменять остальные.
func (e *SecurityRuleEngine) Observe(ctx context.Context, ev natspkg.WatchEvent) {
	if e == nil {
		return
	}
	e.observe(ctx, ruleEvent{
		EventID:         ev.EventID,
		CameraID:        ev.CameraID,
		CameraName:      ev.CameraName,
		ObjectClass:     ev.ObjectClass,
		MatchType:       ev.MatchType,
		TriggerType:     ev.TriggerType,
		TriggerDetail:   ev.TriggerDetail,
		MatchedName:     ev.MatchedName,
		MatchedID:       ev.MatchedID,
		MatchedUserID:   ev.MatchedUserID,
		MatchedUserName: ev.MatchedUserName,
		Similarity:      ev.MatchSimilarity,
		Confidence:      ev.Confidence,
		Crossing:        ev.Crossing,
		SpeedKMH:        ev.SpeedKMH,
		SpeedDir:        ev.SpeedDir,
		PlateText:       ev.PlateText,
		SpeechText:      ev.SpeechText,
		SpeechSeconds:   ev.SpeechSeconds,
		Color:           ev.Color,
		VehicleColor:    ev.VehicleColor,
		Snapshot:        ev.Snapshot,
		Time:            ev.Time,
	})
}

// ObserveACS выполняет правила на событии доступа СКУД.
//
// Событие доступа — уже готовая причина для действий: не нужен ни кадр,
// ни детекция. Поэтому правила СКУД срабатывают и днём, когда видеоаналитика
// молчит: проход по чужой карте — повод независимо от времени суток.
func (e *SecurityRuleEngine) ObserveACS(ctx context.Context, ev domain.ACSEvent, ctrl domain.ACSController) {
	if e == nil || ev.ControllerID == uuid.Nil {
		return
	}
	// Взлом и «дверь открыта» опираются на то, был ли проход. Запоминаем
	// законные открытия до проверки условий: одно и то же событие и
	// правило, и условие читают из этой карты.
	e.rememberGrant(ev)

	cameraID := uuid.Nil
	if ev.CameraID != nil {
		cameraID = *ev.CameraID
	} else if ctrl.CameraID != nil {
		cameraID = *ctrl.CameraID
	}

	e.observe(ctx, ruleEvent{
		CameraID:     cameraID,
		CameraName:   ctrl.Name,
		ControllerID: ev.ControllerID,
		ObjectClass:  domain.ObjectClassACS,
		TriggerType:  string(domain.TriggerACS),
		// Имя владельца карты: без него правило не может сказать
		// «Добро пожаловать, Катя» — в событии есть только код метки.
		MatchedName:   e.cardOwnerName(ctx, ev),
		TriggerDetail: acsTriggerDetail(ev),
		Snapshot:      nil,
		Time:          ev.Timestamp,
		ACS:           &ev,
	})
}

// ruleEvent — общее представление события для правил.
//
// События приходят из двух разных источников: детекция (WatchEvent из NATS)
// и журнал СКУД (ACSEvent от контроллера). Условия правил общие, поэтому
// источники приводятся к одному виду здесь, а не размножаются по каждой
// проверке.
type ruleEvent struct {
	// EventID — запись в журнале событий, по которой интерфейс открывает
	// снимок и карточку. Нулевой у события СКУД и у внешнего сигнала.
	EventID       uuid.UUID
	CameraID      uuid.UUID
	CameraName    string
	ControllerID  uuid.UUID
	ObjectClass   string
	MatchType     string
	TriggerType   string
	TriggerDetail string
	MatchedName   string
	// MatchedID — запись справочника, к которой привязано событие: id лица
	// для события-лица, id номера для события-номера. Нулевой, если событие
	// не опознано. По нему работает условие «конкретное лицо».
	MatchedID uuid.UUID
	// MatchedUserID и MatchedUserName — пользователь сервера, к которому
	// привязан распознанный номер в справочнике номеров или лицо в
	// справочнике лиц. nil — запись в справочнике есть, но к учётной
	// записи не привязана (или событие не про номер и не про лицо).
	MatchedUserID   *uuid.UUID
	MatchedUserName string
	// Similarity — похожесть совпадения со справочником (лицо); 0 —
	// совпадения нет либо источник его не считает.
	Similarity float64
	// Confidence — уверенность детекции события (0 — источник её не даёт:
	// СКУД, внешние сигналы).
	Confidence float64
	// Crossing — направление пересечения линии камеры (forward/backward).
	// Пусто — событие не про пересечение линии либо у камеры не включена
	// линия.
	Crossing  string
	PlateText string
	// SpeedKMH — измеренная скорость машины, км/ч; ноль — замера нет.
	// SpeedDir — направление проезда по рубежам (forward/backward).
	//
	// Нужны условию «машина быстрее 60 км/ч» и подстановке {speed} в
	// тексте уведомления: без числа оператору нечем подтвердить, что
	// сценарий сработал по делу.
	SpeedKMH float64
	SpeedDir string
	// SpeechText — текст распознанной фразы; есть только у события речи
	// (класс speech). У остальных пусто, и условие по словам не выполнено.
	SpeechText string
	// SpeechSeconds — длина фразы. Нужна только для объяснения отказа:
	// по фразе короче секунды вектор говорящего не считается, голос не
	// опознаётся, и оператор должен видеть, что дело в длине фразы.
	SpeechSeconds float64
	// Color — цвет объекта от детектора (metadata.color), VehicleColor —
	// цвет машины от модели атрибутов (metadata.vehicle_color). Оба
	// приходит разными движками, и «белая машина» может быть заполена
	// любым из них.
	Color        string
	VehicleColor string
	Snapshot     []byte
	Time         time.Time
	// ACS не nil только для события доступа: в нём тип события, карта и
	// дверь, по которым считаются условия СКУД.
	ACS *domain.ACSEvent
}

// observe — общая часть выполнения правил для любого источника события.
func (e *SecurityRuleEngine) observe(ctx context.Context, ev ruleEvent) {
	e.reload(ctx)

	// Запоминаем, когда на камере видели известное лицо: по этой памяти
	// сценарий по голосу проверяет «и владелец в кадре» (require_face_sec).
	e.rememberFace(ev)

	e.mu.RLock()
	rules := append([]domain.SecurityRule(nil), e.rules...)
	e.mu.RUnlock()
	if len(rules) == 0 {
		return
	}

	mode, ok := e.security.Mode(ctx)
	if !ok {
		return
	}
	// Снято с охраны — правило не срабатывает, если оно явно не просило
	// обратного. Иначе «сняли охрану» означало бы только снятие заголовка,
	// а запись и озвучка продолжались бы.
	//
	// Исключение — правила any_mode (и явно включённые в «снято»): открытие
	// ворот по своему номеру — сценарий, а не реакция на тревогу, и должен
	// работать в любом режиме.
	if mode.Code == domain.SecurityModeDisarmed {
		explicit := false
		for _, r := range rules {
			if r.AnyMode || containsStr(r.ModeCodes, domain.SecurityModeDisarmed) {
				explicit = true
				break
			}
		}
		if !explicit {
			return
		}
	}

	for _, rule := range rules {
		if !rule.Active {
			continue
		}
		if !rule.AnyMode && !ruleMatchesMode(rule, mode.Code) {
			continue
		}
		if fails := e.ruleMatchesEvent(rule, ev); len(fails) > 0 {
			e.noteReject(rule, ev, fails)
			continue
		}
		if !e.cooldownAllows(rule, ev.CameraID) {
			e.noteReject(rule, ev, []ruleReject{{
				key:    "cooldown",
				detail: fmt.Sprintf("пауза между срабатываниями: %d с", rule.CooldownSec),
			}})
			continue
		}
		// Пауза по номеру: один проезд даёт несколько чтений, и открывать
		// ворота или дёргать вебхук на каждое чтение нельзя.
		if !e.plateCooldownAllows(rule, ev.PlateText) {
			continue
		}
		// Один внешний сигнал создаёт событие на каждой камере источника.
		// Без этой проверки правило, говорящее сразу на нескольких
		// динамиках, повторяло бы фразу столько раз, сколько камер.
		if !e.notSameEventTwice(rule, ev) {
			continue
		}
		e.markCooldown(rule, ev.CameraID)
		e.markPlateCooldown(rule, ev.PlateText)
		e.apply(ctx, rule, ev)
		// Счётчик пишем после действий: он отвечает на вопрос «сценарий
		// сработал», и событие, на котором все действия упали, всё равно
		// должно быть видно на странице — иначе «ни разу не срабатывал»
		// вводило бы в заблуждение. Ошибка записи счётчика действия не
		// отменяет.
		e.markTriggered(rule.ID, ruleTriggerDetail(ev))
		// История сработок: что за кадр, кто в нём и что сценарий сделал.
		// Без неё на вопрос «почему в 12:58 открылась калитка» не было чем
		// ответить — оставались только счётчик и время последней сработки.
		e.recordHit(rule, ev)
		log.Info().Str("rule", rule.Name).Str("camera", ev.CameraName).
			Str("mode", mode.Code).Msg("охрана: правило сработало")
	}
}

func ruleMatchesMode(rule domain.SecurityRule, modeCode string) bool {
	if len(rule.ModeCodes) == 0 {
		return modeCode != domain.SecurityModeDisarmed
	}
	return containsStr(rule.ModeCodes, modeCode)
}

// rememberFace запоминает, что на камере видели известное лицо.
//
// Только опознанные лица (known): неопознанный человек в кадре не
// подтверждает, что у двери владелец голоса. Ключа два — по камере и по
// паре «камера + пользователь»: если голос узнан и у него есть владелец,
// сценарий требует именно его лицо (см. faceSeenRecently).
func (e *SecurityRuleEngine) rememberFace(ev ruleEvent) {
	// Класс лица — строка «face», как его пишет детектор (отдельной
	// константы у него нет, в отличие от external/acs/speech).
	if ev.ObjectClass != "face" || ev.MatchType != string(domain.MatchKnown) {
		return
	}
	if ev.CameraID == uuid.Nil {
		return
	}
	at := ev.Time
	if at.IsZero() {
		at = time.Now()
	}
	e.faceMu.Lock()
	defer e.faceMu.Unlock()
	if e.faceSeen == nil {
		e.faceSeen = make(map[string]time.Time)
	}
	e.faceSeen["camera|"+ev.CameraID.String()] = at
	if ev.MatchedUserID != nil {
		e.faceSeen["user|"+ev.CameraID.String()+"|"+ev.MatchedUserID.String()] = at
	}
}

// faceSeenRecently сообщает, видели ли на камере известное лицо за окно до
// события. Владелец голоса известен — требуем именно его лицо; нет —
// годится любое опознанное.
func (e *SecurityRuleEngine) faceSeenRecently(ev ruleEvent, window time.Duration) bool {
	if ev.CameraID == uuid.Nil {
		return false
	}
	at := ev.Time
	if at.IsZero() {
		at = time.Now()
	}
	key := "camera|" + ev.CameraID.String()
	if ev.MatchedUserID != nil {
		key = "user|" + ev.CameraID.String() + "|" + ev.MatchedUserID.String()
	}

	e.faceMu.Lock()
	seen, ok := e.faceSeen[key]
	e.faceMu.Unlock()
	if !ok {
		return false
	}
	diff := at.Sub(seen)
	// Лицо могло попасть в кадр чуть раньше, а событие прийти позже —
	// допускаем небольшой запас «вперёд» по времени события.
	return diff >= -2*time.Second && diff <= window
}

// noteReject запоминает пропуск ради разбора «почему не сработало».
//
// В памяти держим только то, что случилось на «своём» событии: не пишем
// пропуск, когда не сошлись источник, класс, камера или зона — это значит
// лишь «сценарий не про это событие», и такие записи только утопили бы
// объяснение. Всё остальное — уже ответ: не тот человек, не тот номер, цвет,
// направление, порог или пауза. Особенно важен отказ по лицу: 31.12.2026
// «himik лицо» молчал, потому что в сценарии остались идентификаторы
// удалённых эталонов, а новый эталон himik в список не входил.
func (e *SecurityRuleEngine) noteReject(rule domain.SecurityRule, ev ruleEvent, fails []ruleReject) {
	if e == nil || len(fails) == 0 {
		return
	}
	for _, f := range fails {
		switch f.key {
		case "source", "class", "camera", "zone", "acs":
			return
		}
	}
	// Приписка про короткую фразу одна на событие: она одинакова у всех
	// отказов этого события, и «фраза короче секунды» дважды в одной строке
	// только мешает читать причину.
	hint := speechShortHint(ev)
	details := make([]string, 0, len(fails))
	for i, f := range fails {
		d := f.detail
		if hint != "" && i > 0 {
			d = strings.TrimSuffix(d, hint)
		}
		details = append(details, d)
	}
	detail := strings.Join(details, "; ")

	at := ev.Time
	if at.IsZero() {
		at = time.Now()
	}
	rec := domain.SecurityRuleReject{
		RuleID:      rule.ID,
		RuleName:    rule.Name,
		At:          at,
		CameraID:    ev.CameraID,
		CameraName:  ev.CameraName,
		EventID:     ev.EventID,
		ObjectClass: ev.ObjectClass,
		MatchedID:   ev.MatchedID,
		MatchedName: ev.MatchedName,
		PlateText:   ev.PlateText,
		Similarity:  ev.Similarity,
		Confidence:  ev.Confidence,
		Detail:      detail,
	}
	e.rejectsMu.Lock()
	e.rejects = append(e.rejects, rec)
	if len(e.rejects) > ruleRejectKeep {
		e.rejects = append([]domain.SecurityRuleReject(nil), e.rejects[len(e.rejects)-ruleRejectKeep:]...)
	}
	e.rejectsMu.Unlock()

	// В лог — тоже: разбор «почему не открылась калитка» часто смотрят
	// через docker logs, не открывая интерфейс.
	log.Info().Str("rule", rule.Name).Str("camera", ev.CameraName).
		Str("object", ev.ObjectClass).Str("matched", ev.MatchedName).
		Str("reason", detail).Msg("охрана: сценарий не сработал")
}

// Rejects отдаёт последние пропуски сценариев: свежие сверху. ruleID —
// uuid.Nil значит по всем правилам сразу.
func (e *SecurityRuleEngine) Rejects(ruleID uuid.UUID, limit int) []domain.SecurityRuleReject {
	if e == nil {
		return nil
	}
	if limit <= 0 || limit > ruleRejectKeep {
		limit = 50
	}
	e.rejectsMu.Lock()
	defer e.rejectsMu.Unlock()
	out := make([]domain.SecurityRuleReject, 0, limit)
	for i := len(e.rejects) - 1; i >= 0 && len(out) < limit; i-- {
		r := e.rejects[i]
		if ruleID != uuid.Nil && r.RuleID != ruleID {
			continue
		}
		out = append(out, r)
	}
	return out
}

// rememberGrant запоминает законное открытие двери.
//
// Проход и открытие кнопкой изнутри тоже законны: человек вышел, и
// следующее «дверь открыта» — не взлом.
func (e *SecurityRuleEngine) rememberGrant(ev domain.ACSEvent) {
	switch ev.EventType {
	case "access_granted", "exit_button", "remote_open":
	default:
		return
	}
	key := ev.ControllerID.String() + "|" + ev.DoorID
	e.grantsMu.Lock()
	e.grants[key] = ev.Timestamp
	e.grantsMu.Unlock()
}

// grantedRecently сообщает, открывалась ли дверь законно в последние
// doorGrantWindow.
func (e *SecurityRuleEngine) grantedRecently(ev domain.ACSEvent) bool {
	key := ev.ControllerID.String() + "|" + ev.DoorID
	e.grantsMu.Lock()
	at, ok := e.grants[key]
	e.grantsMu.Unlock()
	if !ok {
		return false
	}
	// Время берём от события, а не от часов: журнал контроллера читается
	// с задержкой, и «сейчас» здесь сдвинуло бы окно вперёд.
	return ev.Timestamp.Sub(at) <= doorGrantWindow
}

// cardOwnerName возвращает имя владельца карты.
//
// Пустая строка — карта не выдавалась или имя не заполнено. Ошибка чтения
// тоже даёт пустую строку: событие доступа должно пройти дальше, а фраза
// без имени лучше, чем отсутствие реакции на проход.
func (e *SecurityRuleEngine) cardOwnerName(ctx context.Context, ev domain.ACSEvent) string {
	if ev.CardNumber == "" || e.db == nil {
		return ""
	}
	var name string
	err := e.db.QueryRow(ctx, `
		SELECT COALESCE(name, '') FROM acs_cards
		WHERE controller_id = $1
		  AND (facility::text || ':' || card::text) = $2
		LIMIT 1`, ev.ControllerID, ev.CardNumber).Scan(&name)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			log.Debug().Err(err).Msg("охрана: имя владельца карты не прочитано")
		}
		return ""
	}
	return strings.TrimSpace(name)
}

// cardKnown сообщает, выдавалась ли карта на этом контроллере.
//
// Проверяем по справочнику сервера, а не по user_id в событии: адаптеры
// контроллеров его не заполняют — они знают только код с метки.
func (e *SecurityRuleEngine) cardKnown(ctx context.Context, ev domain.ACSEvent) bool {
	if ev.CardNumber == "" || e.db == nil {
		return false
	}
	var exists bool
	err := e.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM acs_cards
		               WHERE controller_id = $1
		                 AND (facility::text || ':' || card::text) = $2)`,
		ev.ControllerID, ev.CardNumber).Scan(&exists)
	if err != nil {
		// Ошибку чтения трактуем как «карта известна»: ложная тревога по
		// базе с неизвестной картой хуже, чем пропущенное уведомление.
		log.Warn().Err(err).Msg("охрана: не удалось проверить карту в справочнике")
		return true
	}
	return exists
}

// ruleReject — почему событие не прошло условие сценария.
//
// Ключ машинный: по нему решается, показывать ли пропуск оператору (см.
// noteReject). Подробность — готовая строка с числами: «похожесть 0.45
// ниже порога 0.50». Без неё на вопрос «лицо распознали, почему сценарий
// не сработал» приходилось отвечать сверкой порогов руками.
type ruleReject struct {
	key    string
	detail string
}

// ruleMatchesEvent проверяет условия события: источник, класс, справочник,
// зону. Возвращает пустой список, если событие подходит правилу; иначе —
// все причины отказа, чтобы разбор не начинался с догадок.
func (e *SecurityRuleEngine) ruleMatchesEvent(rule domain.SecurityRule, ev ruleEvent) []ruleReject {
	var fails []ruleReject

	// Источник: внешние сигналы приходят с классом external.
	source := "detection"
	switch ev.ObjectClass {
	case domain.ObjectClassExternal:
		source = "external"
	case domain.ObjectClassACS:
		source = "acs"
	case domain.ObjectClassSpeech:
		// Распознанная фраза: повод не объект в кадре, а сказанные слова.
		source = "speech"
	}
	if rule.Source != "" && rule.Source != source {
		fails = append(fails, ruleReject{key: "source",
			detail: fmt.Sprintf("источник события «%s», сценарий ждёт «%s»", source, rule.Source)})
	}

	// У СКУД класса объекта нет, зато есть условия доступа, и они лежат
	// в том же поле MatchTypes: набор полей у правил общий, а в
	// интерфейсе для источника «СКУД» показываются условия доступа.
	if ev.ACS != nil {
		if !e.acsConditionsMatch(rule, *ev.ACS) {
			fails = append(fails, ruleReject{key: "acs", detail: "условие доступа не выполнено"})
		}
	} else {
		if len(rule.ObjectClasses) > 0 && !containsStr(rule.ObjectClasses, ev.ObjectClass) {
			fails = append(fails, ruleReject{key: "class",
				detail: fmt.Sprintf("класс события «%s» не входит в условия сценария", ev.ObjectClass)})
		}
		if len(rule.MatchTypes) > 0 && !containsStr(rule.MatchTypes, ev.MatchType) {
			detail := fmt.Sprintf("совпадение «%s» не входит в условия сценария", ev.MatchType)
			if ev.MatchType == string(domain.MatchUnknown) {
				detail += speechShortHint(ev)
			}
			fails = append(fails, ruleReject{key: "match", detail: detail})
		}
	}

	// Условие по номеру. Пустой список — реакции на конкретные номера нет.
	// Без текста номера (человек, машина без чтения) условие не выполнено:
	// иначе правило «А123ВС77 → открыть ворота» срабатывало бы на любого.
	if len(rule.PlatePatterns) > 0 && !plateMatchesAny(ev.PlateText, rule.PlatePatterns) {
		fails = append(fails, ruleReject{key: "plate", detail: "номер не подходит ни под один шаблон сценария"})
	}

	// Условие по словам: стоп-слово или фраза, которую надо услышать.
	// Сравнение по словам, а не по подстроке: «караул» в «караульном» —
	// не тот повод (см. textsearch.PhraseMatch). Пустой список — реакции
	// на слова нет, сценарий по речи сработает на любую фразу.
	if len(rule.SpeechPatterns) > 0 && !phraseMatchesAny(ev.SpeechText, rule.SpeechPatterns) {
		detail := "фраза не распознана, а сценарий ждёт слов"
		if text := strings.TrimSpace(ev.SpeechText); text != "" {
			detail = fmt.Sprintf("фраза «%s» не подходит ни под один шаблон сценария", text)
		}
		fails = append(fails, ruleReject{key: "speech", detail: detail})
	}

	// Подтверждение лицом: «и владельца в кадре». Голос с камеры можно
	// записать, а голосовые отпечатки — подсказка, а не замок, поэтому
	// сценарий с открытием двери может требовать, чтобы владелец был
	// виден на той же камере за последние N секунд.
	if rule.RequireFaceSec > 0 &&
		!e.faceSeenRecently(ev, time.Duration(rule.RequireFaceSec)*time.Second) {
		detail := fmt.Sprintf("известное лицо не видно в кадре последние %d с", rule.RequireFaceSec)
		if ev.MatchedUserID != nil {
			detail = fmt.Sprintf("лицо владельца голоса не видно в кадре последние %d с", rule.RequireFaceSec)
		}
		fails = append(fails, ruleReject{key: "face_confirm", detail: detail})
	}

	// Камеры сценария: пусто — любая. Сравнение по ID, а не по имени:
	// камеру могут переименовать, а событие остаётся её.
	if len(rule.CameraIDs) > 0 && (ev.CameraID == uuid.Nil || !containsUUID(rule.CameraIDs, ev.CameraID)) {
		fails = append(fails, ruleReject{key: "camera",
			detail: fmt.Sprintf("камера «%s» не входит в условия сценария", ev.CameraName)})
	}

	// Цвет объекта: «белая машина» — это цвет из детекции (white), а не
	// номер. Сравниваем без учёта регистра и с обоими полями: общий color
	// пишет детектор, vehicle_color — модель атрибутов машины.
	if len(rule.Colors) > 0 && !colorMatchesAny(ev.Color, ev.VehicleColor, rule.Colors) {
		fails = append(fails, ruleReject{key: "color",
			detail: fmt.Sprintf("цвет «%s» не входит в условия сценария", ev.Color)})
	}

	// Направление пересечения линии: пусто в правиле — не важно. Событие без
	// направления (линия на камере не нарисована либо детектор не прислал
	// crossing) условие не выполняет: лучше не сработать, чем открыть ворота
	// не в ту сторону.
	//
	// У замеров скорости своё направление — по рубежам (speed_dir):
	// подставляем его, чтобы одно условие «направление» работало и для
	// линии, и для скорости.
	direction := ev.Crossing
	if direction == "" {
		direction = ev.SpeedDir
	}
	if len(rule.Directions) > 0 && !containsStr(rule.Directions, direction) {
		fails = append(fails, ruleReject{key: "direction",
			detail: fmt.Sprintf("направление «%s» не входит в условия сценария", direction)})
	}

	// Скорость машины: «быстрее 60 км/ч» или «медленнее 10 км/ч». Событие
	// без замера условие не выполняет: «быстрее 60» требует числа, а не
	// догадки, а «медленнее 10» не должно срабатывать на каждого пешехода.
	if rule.MinSpeedKMH > 0 || rule.MaxSpeedKMH > 0 {
		switch {
		case ev.SpeedKMH <= 0:
			fails = append(fails, ruleReject{key: "speed",
				detail: "скорость не измерена: у камеры не заданы рубежи или событие не про машину"})
		case rule.MinSpeedKMH > 0 && ev.SpeedKMH < rule.MinSpeedKMH:
			fails = append(fails, ruleReject{key: "speed",
				detail: fmt.Sprintf("скорость %.0f км/ч ниже порога %.0f км/ч",
					ev.SpeedKMH, rule.MinSpeedKMH)})
		case rule.MaxSpeedKMH > 0 && ev.SpeedKMH > rule.MaxSpeedKMH:
			fails = append(fails, ruleReject{key: "speed",
				detail: fmt.Sprintf("скорость %.0f км/ч выше порога %.0f км/ч",
					ev.SpeedKMH, rule.MaxSpeedKMH)})
		}
	}

	// Пользователь сервера, к которому привязан номер: «приехал пользователь
	// Катя» — без перечисления её номеров в шаблоне. Номер есть в
	// справочнике, но без привязки — условие не выполнено.
	if len(rule.UserIDs) > 0 {
		if ev.MatchedUserID == nil || !containsUUID(rule.UserIDs, *ev.MatchedUserID) {
			fails = append(fails, ruleReject{key: "user",
				detail: "распознанная запись не привязана к пользователю сценария" + speechShortHint(ev)})
		}
	}

	// Конкретное лицо из справочника. Событие без опознанной записи
	// (лицо не узнано либо это другой объект) условие не выполняет: иначе
	// «пришёл Иван — открыть дверь» срабатывал бы на кого угодно.
	if len(rule.FaceIDs) > 0 {
		if ev.MatchedID == uuid.Nil || !containsUUID(rule.FaceIDs, ev.MatchedID) {
			fails = append(fails, ruleReject{key: "face",
				detail: fmt.Sprintf("распознанная запись «%s» не входит в условия сценария", ev.MatchedName) + speechShortHint(ev)})
		}
	}

	// Уверенность детекции: «не открывать дверь по лицу, которого детектор
	// толком не разглядел». 30.12.2026 лицо в кадре было 14×24 пикселя с
	// оценкой 0.58 — правило по такой детекции открыло калитку чужому.
	// У СКУД и внешних сигналов уверенности нет (ноль), и условие по ним
	// не выполнено — сценарий с порогом всё равно останется про детекцию.
	if rule.MinConfidence > 0 && ev.Confidence < rule.MinConfidence {
		fails = append(fails, ruleReject{key: "confidence",
			detail: fmt.Sprintf("уверенность детекции %.2f ниже порога %.2f",
				ev.Confidence, rule.MinConfidence)})
	}

	// Похожесть совпадения со справочником: событие без опознанной записи
	// (unknown) условие не выполняет — «лицо, похожее на himik с
	// уверенностью 0.5» без himik'а в кадре ничего не значит.
	if rule.MinSimilarity > 0 {
		switch {
		case ev.MatchedID == uuid.Nil:
			fails = append(fails, ruleReject{key: "similarity",
				detail: fmt.Sprintf("запись не опознана, а сценарий требует похожесть не ниже %.2f",
					rule.MinSimilarity)})
		case ev.Similarity < rule.MinSimilarity:
			fails = append(fails, ruleReject{key: "similarity",
				detail: fmt.Sprintf("похожесть %.2f ниже порога %.2f",
					ev.Similarity, rule.MinSimilarity)})
		}
	}

	// Окно времени и дни недели — по местному времени сервера: оператор
	// задаёт «с 8 до 20 по будням» в том же часовом поясе, в котором живёт.
	if !ruleTimeMatches(rule, ev.Time) {
		fails = append(fails, ruleReject{key: "time", detail: "время события вне окна сценария"})
	}

	// Зоны — запрос в базу, поэтому только когда остальное уже сошлось:
	// отсеянному по камере событию зона ничего не добавит к ответу.
	if len(fails) == 0 && len(rule.ZoneIDs) > 0 {
		zones, err := e.security.Zones(context.Background())
		if err != nil {
			fails = append(fails, ruleReject{key: "zone", detail: "зоны сценария не прочитаны"})
		} else if !zoneHit(rule, ev, zones) {
			fails = append(fails, ruleReject{key: "zone", detail: "событие вне зон сценария"})
		}
	}
	return fails
}

// zoneHit сообщает, попадает ли событие в одну из зон правила.
//
// Камера и контроллер равноправны: у события доступа камеры может не быть
// вовсе, а у события детекции нет контроллера. Зона описывает место, и
// принадлежность доказывается любым из двух способов.
func zoneHit(rule domain.SecurityRule, ev ruleEvent, zones []domain.SecurityZone) bool {
	for _, z := range zones {
		if !containsUUID(rule.ZoneIDs, z.ID) {
			continue
		}
		if ev.CameraID != uuid.Nil && containsUUID(z.CameraIDs, ev.CameraID) {
			return true
		}
		if ev.ControllerID != uuid.Nil && containsUUID(z.ControllerIDs, ev.ControllerID) {
			return true
		}
	}
	return false
}

// acsConditionsMatch проверяет условия правила для источника «СКУД».
//
// Пустой список — любое событие доступа. Значение из списка считается
// выполненным, если это тип события («door_forced», «access_denied»)
// либо составное условие:
//
//	unknown_card        — карта предъявлена, но не выдавалась;
//	door_without_access — дверь открыли, а прохода не было.
func (e *SecurityRuleEngine) acsConditionsMatch(rule domain.SecurityRule, ev domain.ACSEvent) bool {
	if len(rule.MatchTypes) == 0 {
		return true
	}
	for _, cond := range rule.MatchTypes {
		switch cond {
		case "unknown_card":
			// Отказ по неизвестной карте приходит и как access_denied, и как
			// auth_failed: у Z5R это разные коды на один и тот же случай.
			if ev.CardNumber != "" && !e.cardKnown(context.Background(), ev) {
				return true
			}
		case "door_without_access":
			if isDoorOpenEvent(ev.EventType) && !e.grantedRecently(ev) {
				return true
			}
		default:
			if cond == ev.EventType {
				return true
			}
		}
	}
	return false
}

// isDoorOpenEvent — события, означающие «дверь открылась».
func isDoorOpenEvent(eventType string) bool {
	return eventType == "door_forced" || eventType == "door_open"
}

// acsTriggerDetail описывает проход для архива: код события и карта.
//
// Своя функция, а не triggerDetail из acs_capture_service.go: тот принимает
// domain.ACSEvent и лежит рядом со съёмкой, но правило должно оставаться
// работоспособным и без включённой фотофиксации.
func acsTriggerDetail(ev domain.ACSEvent) string {
	if ev.CardNumber == "" {
		return ev.EventType
	}
	return ev.EventType + " (" + ev.CardNumber + ")"
}

// sameEventWindow — сколько живёт отметка «это событие уже отработано».
//
// Секунда с небольшим: события одного сигнала создаются в одном цикле и
// различаются только камерой, а настоящее повторное срабатывание приходит
// позже и с другим временем.
const sameEventWindow = 3 * time.Second

// notSameEventTwice сообщает, не отрабатывало ли правило это же событие.
//
// Ключ — правило, тип и подробность срабатывания, время с точностью до
// секунды. Камера в ключ не входит намеренно: одно открытие ворот даёт
// по событию на каждой камере источника, и это одно событие, а не два.
func (e *SecurityRuleEngine) notSameEventTwice(rule domain.SecurityRule, ev ruleEvent) bool {
	key := rule.ID.String() + "|" + ev.TriggerType + "|" + ev.TriggerDetail + "|" +
		ev.Time.Truncate(time.Second).Format(time.RFC3339)
	now := time.Now()

	e.recentMu.Lock()
	defer e.recentMu.Unlock()

	// Чистим старые отметки заодно: карта иначе растёт с каждым событием.
	for k, at := range e.recent {
		if now.Sub(at) > sameEventWindow {
			delete(e.recent, k)
		}
	}
	if at, ok := e.recent[key]; ok && now.Sub(at) <= sameEventWindow {
		return false
	}
	e.recent[key] = now
	return true
}

func (e *SecurityRuleEngine) cooldownAllows(rule domain.SecurityRule, cameraID uuid.UUID) bool {
	if rule.CooldownSec <= 0 {
		return true
	}
	key := rule.ID.String() + "|" + cameraID.String()
	e.cooldownsMu.Lock()
	defer e.cooldownsMu.Unlock()
	if last, ok := e.cooldowns[key]; ok &&
		time.Since(last) < time.Duration(rule.CooldownSec)*time.Second {
		return false
	}
	return true
}

func (e *SecurityRuleEngine) markCooldown(rule domain.SecurityRule, cameraID uuid.UUID) {
	key := rule.ID.String() + "|" + cameraID.String()
	e.cooldownsMu.Lock()
	e.cooldowns[key] = time.Now()
	e.cooldownsMu.Unlock()
}

// apply выполняет действия правила.
func (e *SecurityRuleEngine) apply(ctx context.Context, rule domain.SecurityRule, ev ruleEvent) {
	act := rule.Actions

	if act.Record != nil && e.recorder != nil {
		cameras := act.Record.CameraIDs
		if act.Record.Mode == "zone" || len(cameras) == 0 {
			cameras = []uuid.UUID{ev.CameraID}
		}
		for _, camID := range cameras {
			if camID == uuid.Nil {
				continue
			}
			pre, post := act.Record.PreSec, act.Record.PostSec
			trigger := ruleClipTriggerFor(ev)
			e.recorder.HandleRuleClip(ctx, camID, ev.Time, pre, post, trigger,
				rule.Name+": "+ev.TriggerDetail)
		}
	}

	if act.Speak != nil && e.speak != nil && act.Speak.Text != "" {
		// Камеры: перечисленные в правиле, иначе камера события. Правило
		// может говорить сразу на нескольких динамиках — у ворот и на
		// въезде, — потому что событие приходит только с одной камеры.
		cameras := act.Speak.CameraIDs
		if len(cameras) == 0 && ev.CameraID != uuid.Nil {
			cameras = []uuid.UUID{ev.CameraID}
		}
		text := RenderSpeakText(act.Speak.Text, rulePlaceholders(ev))
		delay := time.Duration(act.Speak.DelaySec) * time.Second
		if err := e.speak.SpeakMany(ctx, cameras, text, act.Speak.Voice, act.Speak.Repeat, delay); err != nil {
			log.Warn().Err(err).Str("rule", rule.Name).Msg("охрана: озвучка не выполнена")
		}
	}

	if act.Notify != nil && e.notifier != nil {
		// Шаблон текста — тот же набор подстановок, что у озвучки: оператор
		// пишет «{name|гость} у ворот» один раз и получает имя в сообщении.
		detail := RenderNotifyText(act.Notify.Detail, rulePlaceholders(ev))
		if detail == "" {
			detail = ev.TriggerDetail
		}
		// Звук фразы: сценарий «услышали „иван иди спать“ — прислать
		// голосовое» прикладывает к уведомлению саму фразу. Путь к клипу
		// лежит у события речи (audio_events.clip_path), канал сам
		// перекодирует WAV в голосовое.
		audioPath := ""
		if act.Notify.Attachment == domain.NotifyAttachAudio {
			if ev.ObjectClass == domain.ObjectClassSpeech {
				audioPath = e.speechClipPath(ctx, ev.EventID)
			}
			if audioPath == "" {
				log.Warn().Str("rule", rule.Name).
					Msg("охрана: звук фразы запрошен уведомлением, но у события его нет — уйдёт текст")
			}
		}
		e.notifier.Notify(ctx, notify.Event{
			EventID:    ev.EventID,
			Type:       ev.TriggerType,
			CameraID:   ev.CameraID,
			CameraName: ev.CameraName,
			Detail:     rule.Name + ": " + detail,
			Class:      ev.ObjectClass,
			Time:       ev.Time,
			Snapshot:   ev.Snapshot,
			AudioPath:  audioPath,
			// Каналы и вложение — как выбрал сценарий; пусто означает
			// «по настройкам каналов», то есть прежнее поведение.
			Channels:   act.Notify.Channels,
			Attachment: act.Notify.Attachment,
		})
	}

	if act.PTZ != nil && e.ptz != nil && act.PTZ.CameraID != uuid.Nil {
		if err := e.ptz(ctx, act.PTZ.CameraID, act.PTZ.Preset); err != nil {
			log.Warn().Err(err).Str("rule", rule.Name).Msg("охрана: пресет PTZ не применён")
		}
	}

	if act.OpenDoor != nil && act.OpenDoor.ControllerID != uuid.Nil && e.openDoor != nil {
		controllerID, doorID := act.OpenDoor.ControllerID, act.OpenDoor.DoorID
		// Отдельная горутина: контроллер отвечает по сети до нескольких
		// секунд, а задерживать обработку остальных событий из-за открытия
		// ворот нельзя — номер уже прочитан, и другие события идут следом.
		go func() {
			if err := e.openDoor(context.Background(), controllerID, doorID); err != nil {
				log.Warn().Err(err).Str("rule", rule.Name).
					Str("controller", controllerID.String()).Str("door", doorID).
					Msg("охрана: не удалось открыть дверь")
				return
			}
			log.Info().Str("rule", rule.Name).Str("controller", controllerID.String()).
				Str("door", doorID).Str("plate", ev.PlateText).
				Msg("охрана: дверь открыта по правилу")
		}()
	}

	if act.HTTP != nil && strings.TrimSpace(act.HTTP.URL) != "" {
		action := *act.HTTP
		// В горутине: внешний сервер может не ответить, а событие охраны
		// не должно этого ждать.
		go func() {
			if err := runHTTPAction(action, ev, rule.Name); err != nil {
				log.Warn().Err(err).Str("rule", rule.Name).Str("url", action.URL).
					Msg("охрана: HTTP-действие не выполнено")
			}
		}()
	}

	if act.HomeAssistant != nil && e.haCall != nil && strings.TrimSpace(act.HomeAssistant.EntityID) != "" {
		entityID, haAction := act.HomeAssistant.EntityID, act.HomeAssistant.Action
		// Тоже в горутине: Home Assistant может думать над командой
		// несколько секунд, а событие уже прочитано и идёт дальше.
		go func() {
			if err := e.haCall(context.Background(), entityID, haAction); err != nil {
				log.Warn().Err(err).Str("rule", rule.Name).Str("entity", entityID).
					Msg("охрана: действие Home Assistant не выполнено")
				return
			}
			log.Info().Str("rule", rule.Name).Str("entity", entityID).
				Str("action", haAction).Str("plate", ev.PlateText).
				Msg("охрана: действие Home Assistant выполнено")
		}()
	}

	if act.Webhook != nil {
		// Вебхуки уже отправляются подписчикам на каждое событие детекции;
		// отдельное действие оставлено под будущие сценарии и сейчас только
		// фиксируется в журнале, чтобы не выглядело «настроил и не работает».
		log.Debug().Str("rule", rule.Name).Str("event", act.Webhook.Event).
			Msg("охрана: действие webhook отмечено (используйте подписки вебхуков)")
	}
}

// recordHit записывает сработку сценария в историю.
//
// Ошибка не влияет на сработку: дверь уже открыта и фраза уже сказана, а
// история — журнал для разбора потом. Пишем после действий: там уже видны
// текст фразы и канал уведомления, и в истории они должны быть те же.
func (e *SecurityRuleEngine) recordHit(rule domain.SecurityRule, ev ruleEvent) {
	if e == nil || e.db == nil || rule.ID == uuid.Nil {
		return
	}
	actions, err := json.Marshal(ruleHitActions(rule, ev))
	if err != nil {
		actions = []byte("{}")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	at := ev.Time
	if at.IsZero() {
		at = time.Now()
	}
	if _, execErr := e.db.Exec(ctx, `
		INSERT INTO security_rule_hits
			(rule_id, rule_name, at, camera_id, camera_name, event_id, object_class,
			 matched_id, matched_name, plate_text, similarity, confidence, detail, actions)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14::jsonb)`,
		rule.ID, rule.Name, at, nullUUID(ev.CameraID), ev.CameraName,
		nullUUID(ev.EventID), ev.ObjectClass, nullUUID(ev.MatchedID),
		ev.MatchedName, ev.PlateText, ev.Similarity, ev.Confidence,
		ruleTriggerDetail(ev), actions); execErr != nil {
		log.Warn().Err(execErr).Str("rule", rule.Name).
			Msg("охрана: не удалось записать сработку в историю")
	}
}

// ruleHitActions — что сценарий сделал, понятными ключами.
//
// Подписи — в интерфейсе: здесь только факт и подробность (текст фразы,
// номер двери, канал). Храним пары «ключ — значение», а не готовый текст,
// чтобы история читалась и на других языках, и без интерфейса.
func ruleHitActions(rule domain.SecurityRule, ev ruleEvent) map[string]string {
	act := rule.Actions
	out := make(map[string]string, 6)
	if act.Record != nil {
		out["record"] = "clip"
	}
	if act.Speak != nil && strings.TrimSpace(act.Speak.Text) != "" {
		out["speak"] = RenderSpeakText(act.Speak.Text, rulePlaceholders(ev))
	}
	if act.Notify != nil {
		detail := RenderNotifyText(act.Notify.Detail, rulePlaceholders(ev))
		if detail == "" {
			detail = ev.TriggerDetail
		}
		out["notify"] = detail
		if len(act.Notify.Channels) > 0 {
			out["notify_channels"] = strings.Join(act.Notify.Channels, ",")
		}
		if act.Notify.Attachment != "" {
			out["notify_attachment"] = act.Notify.Attachment
		}
	}
	if act.OpenDoor != nil {
		out["open_door"] = act.OpenDoor.DoorID
	}
	if act.PTZ != nil {
		// Пресет — строка: у части камер это имя пресета, у части число,
		// и приводить к числу в журнале сработок нечего.
		out["ptz"] = strings.TrimSpace("пресет " + act.PTZ.Preset)
	}
	if act.HTTP != nil && strings.TrimSpace(act.HTTP.URL) != "" {
		out["http"] = act.HTTP.URL
	}
	if act.HomeAssistant != nil && strings.TrimSpace(act.HomeAssistant.EntityID) != "" {
		out["home_assistant"] = strings.TrimSpace(
			act.HomeAssistant.EntityID + " " + act.HomeAssistant.Action)
	}
	return out
}

// nullUUID превращает нулевой UUID в NULL: колонки event_id, camera_id и
// matched_id необязательны, а uuid.Nil в базе — «камера с нулевым id»,
// которой не существует.
func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// Hits возвращает историю сработок: по одному правилу либо по всем сразу
// (ruleID == uuid.Nil). Свежие сверху.
func (e *SecurityRuleEngine) Hits(ctx context.Context, ruleID uuid.UUID, limit int) ([]domain.SecurityRuleHit, error) {
	if e == nil || e.db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	query := `
		SELECT h.id, h.rule_id, h.rule_name, h.at, h.camera_id, h.camera_name,
		       h.event_id, h.object_class, h.matched_id, h.matched_name,
		       h.plate_text, h.similarity, h.confidence, h.detail, h.actions,
		       h.created_at, COALESCE(e.snapshot_path, '')
		FROM security_rule_hits h
		LEFT JOIN detection_events e ON e.id = h.event_id`
	args := []any{}
	if ruleID != uuid.Nil {
		query += ` WHERE h.rule_id = $1`
		args = append(args, ruleID)
	}
	query += ` ORDER BY h.at DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit)

	rows, err := e.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecurityRuleHit, 0, limit)
	for rows.Next() {
		var (
			hit                 domain.SecurityRuleHit
			cameraID, matchedID *uuid.UUID
			eventID             *uuid.UUID
			actionsRaw          []byte
			snapshotPath        string
		)
		if scanErr := rows.Scan(&hit.ID, &hit.RuleID, &hit.RuleName, &hit.At,
			&cameraID, &hit.CameraName, &eventID, &hit.ObjectClass,
			&matchedID, &hit.MatchedName, &hit.PlateText,
			&hit.Similarity, &hit.Confidence, &hit.Detail, &actionsRaw,
			&hit.CreatedAt, &snapshotPath); scanErr != nil {
			return nil, scanErr
		}
		if cameraID != nil {
			hit.CameraID = *cameraID
		}
		if matchedID != nil {
			hit.MatchedID = *matchedID
		}
		if eventID != nil {
			hit.EventID = eventID.String()
			// Снимок берётся из журнала событий по ссылке: копия в истории
			// разошлась бы с ним после чистки архива и стоила бы места.
			// Ссылку даём только когда снимок есть: у части событий его
			// нет, и картинка в истории была бы битой.
			if snapshotPath != "" {
				hit.SnapshotURL = "/api/v1/events/" + hit.EventID + "/snapshot"
			}
		}
		if len(actionsRaw) > 0 {
			_ = json.Unmarshal(actionsRaw, &hit.Actions)
		}
		if hit.Actions == nil {
			hit.Actions = map[string]string{}
		}
		out = append(out, hit)
	}
	return out, rows.Err()
}

// markTriggered записывает срабатывание правила в базу.
//
// Именно в базу, а не в память движка: страница «Сценарии» читает правила
// прямо из таблицы (List), и счётчик в памяти она бы не увидела. Запрос
// простой и по первичному ключу — держать его синхронно дешевле, чем
// горутину на каждое срабатывание.
func (e *SecurityRuleEngine) markTriggered(ruleID uuid.UUID, detail string) {
	if e == nil || e.db == nil || ruleID == uuid.Nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := e.db.Exec(ctx, `
		UPDATE security_rules
		SET triggered_count = triggered_count + 1,
		    last_triggered_at = now(),
		    last_trigger_detail = $2
		WHERE id = $1`, ruleID, detail); err != nil {
		log.Warn().Err(err).Str("rule_id", ruleID.String()).
			Msg("охрана: не удалось записать срабатывание правила")
	}
}

// ruleTriggerDetail собирает короткую строку для списка сценариев:
// «Камера · что распознали». Номер показываем вместо общей подробности,
// потому что по нему оператор сразу видит, на какую машину сработал
// сценарий; у СКУД вместо номера — имя владельца карты.
func ruleTriggerDetail(ev ruleEvent) string {
	parts := make([]string, 0, 2)
	if ev.CameraName != "" {
		parts = append(parts, ev.CameraName)
	}
	switch {
	case ev.ObjectClass == domain.ObjectClassSpeech && ev.SpeechText != "":
		// У речи главное — что сказали; кто сказал, идёт следом:
		// «домофон · Караул · himik».
		parts = append(parts, ev.SpeechText)
		if ev.MatchedName != "" {
			parts = append(parts, ev.MatchedName)
		}
	case ev.SpeedKMH > 0:
		// У замера скорости главное — число: «въезд · 73 км/ч · car».
		parts = append(parts, fmt.Sprintf("%.0f км/ч", ev.SpeedKMH))
		if ev.ObjectClass != "" {
			parts = append(parts, ev.ObjectClass)
		}
	case ev.PlateText != "":
		parts = append(parts, ev.PlateText)
	case ev.MatchedName != "":
		parts = append(parts, ev.MatchedName)
	case ev.TriggerDetail != "":
		parts = append(parts, ev.TriggerDetail)
	case ev.ObjectClass != "":
		parts = append(parts, ev.ObjectClass)
	}
	return strings.Join(parts, " · ")
}

func containsStr(items []string, v string) bool {
	for _, item := range items {
		if item == v {
			return true
		}
	}
	return false
}

func containsUUID(items []uuid.UUID, v uuid.UUID) bool {
	for _, item := range items {
		if item == v {
			return true
		}
	}
	return false
}

// plateMatchesAny сообщает, подходит ли распознанный номер хотя бы под один
// шаблон правила.
//
// Сравнение идёт через textsearch.PlateMatch: номера нормализуются
// (кириллица → латиница, регистр, разделители), «*» означает любое число
// символов. Своя нормализация здесь не нужна — она уже есть для поиска.
func plateMatchesAny(plate string, patterns []string) bool {
	if strings.TrimSpace(plate) == "" {
		return false
	}
	for _, p := range patterns {
		if textsearch.PlateMatch(plate, p) {
			return true
		}
	}
	return false
}

// ruleClipTrigger — чем пометить клип, который записан по решению правила.
//
// У внешнего сигнала, СКУД и речи свои причины: в кадре при этом могло не
// быть никого, и «объекты» в архиве вводили бы в заблуждение.
func ruleClipTrigger(objectClass string) domain.TriggerType {
	switch objectClass {
	case domain.ObjectClassExternal:
		return domain.TriggerExternal
	case domain.ObjectClassACS:
		return domain.TriggerACS
	case domain.ObjectClassSpeech:
		// Запись вызвана сказанной фразой: сценарий по речи попросил клип
		// вокруг момента, когда её услышали.
		return domain.TriggerSpeech
	}
	return domain.TriggerObject
}

// ruleClipTriggerFor — тот же выбор, но с учётом замера скорости.
//
// Скорость — признак события, а не класс объекта: машина остаётся
// машиной, но в архиве запись по сценарию «быстрее 60» должна быть
// помечена своим триггером, иначе её не отличить от обычной детекции.
func ruleClipTriggerFor(ev ruleEvent) domain.TriggerType {
	if ev.SpeedKMH > 0 {
		return domain.TriggerSpeed
	}
	return ruleClipTrigger(ev.ObjectClass)
}

// speechClipPath возвращает путь к звуку сказанной фразы.
//
// Звук лежит в audio_events.clip_path (WAV 16 кГц из детектора). Пусто —
// у события нет клипа (старое событие или хранилище не приняло файл):
// уведомление тогда уйдёт без звука, и это лучше, чем не уйти вовсе.
func (e *SecurityRuleEngine) speechClipPath(ctx context.Context, eventID uuid.UUID) string {
	if e == nil || e.db == nil || eventID == uuid.Nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var path string
	if err := e.db.QueryRow(ctx,
		`SELECT COALESCE(clip_path, '') FROM audio_events WHERE id = $1`,
		eventID).Scan(&path); err != nil {
		return ""
	}
	return path
}

// speechShortHint — приписка к причине отказа для короткой фразы.
//
// Вектор говорящего считается по фразе длиннее секунды: на окне короче
// секунды CAM++ неустойчив (замер 01.01.2027: у своего же голоса 0.37–0.50
// при пороге 0.6). Слово-триггер вроде «кролик» произносится за 0.6 с,
// голос на нём не опознаётся, и сценарий с условием пользователя не
// срабатывает. Без этой приписки оператор ищет причину в голосе и
// справочнике, а дело в длине фразы.
func speechShortHint(ev ruleEvent) string {
	if ev.ObjectClass != domain.ObjectClassSpeech {
		return ""
	}
	if ev.SpeechSeconds <= 0 || ev.SpeechSeconds >= 1.0 {
		return ""
	}
	return " (фраза короче секунды: голос по ней не опознаётся — скажите фразу целиком)"
}

// phraseMatchesAny сообщает, содержит ли фраза хотя бы один шаблон слов.
func phraseMatchesAny(text string, patterns []string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	for _, p := range patterns {
		if textsearch.PhraseMatch(text, p) {
			return true
		}
	}
	return false
}

// colorMatchesAny сообщает, подходит ли цвет события под список цветов
// сценария.
//
// В событии цвет приходит из двух мест: общий color (детектор цвета
// объекта) и vehicle_color (модель атрибутов машины). Сценарий задаётся
// словами вроде «white» — совпадение по любому из полей, без учёта
// регистра и пробелов.
func colorMatchesAny(color, vehicleColor string, want []string) bool {
	have := []string{strings.ToLower(strings.TrimSpace(color)), strings.ToLower(strings.TrimSpace(vehicleColor))}
	for _, w := range want {
		need := strings.ToLower(strings.TrimSpace(w))
		if need == "" {
			continue
		}
		for _, h := range have {
			if h != "" && h == need {
				return true
			}
		}
	}
	return false
}

// ruleTimeMatches проверяет дни недели и окно суток сценария.
//
// Окно через полночь (22:00 → 06:00) и день недели по дню начала — то же
// правило, что у расписания охраны (scheduleActiveAt), и реализация общая:
// иначе «с пятницы вечера до субботы утра» понималось бы в двух местах
// по-разному.
func ruleTimeMatches(rule domain.SecurityRule, at time.Time) bool {
	if len(rule.Weekdays) == 0 && rule.TimeFrom == "" && rule.TimeTo == "" {
		return true
	}
	local := at.In(time.Local)

	days := rule.Weekdays
	if len(days) == 0 {
		// Дни не заданы — окно действует каждый день.
		days = []int{0, 1, 2, 3, 4, 5, 6}
	}
	if rule.TimeFrom == "" || rule.TimeTo == "" {
		// Заданы только дни — проверяем только день недели.
		return weekdayIncluded(days, int(local.Weekday()))
	}
	return scheduleActiveAt(domain.SecuritySchedule{
		Weekdays:  days,
		StartTime: rule.TimeFrom,
		EndTime:   rule.TimeTo,
	}, local)
}

// plateCooldownAllows отвечает, можно ли снова действовать по этому номеру.
//
// Пауза отдельная, а не общая: один проезд даёт несколько чтений номера, и
// без неё ворота открывались бы на каждое чтение, а вебхук уходил бы
// пачкой. Ключ — правило и номер (нормализованный, чтобы «А123ВС77» и
// «A123BC77» считались одним номером).
func (e *SecurityRuleEngine) plateCooldownAllows(rule domain.SecurityRule, plate string) bool {
	if rule.PlateCooldownSec <= 0 || strings.TrimSpace(plate) == "" {
		return true
	}
	key := rule.ID.String() + "|" + textsearch.PlateNorm(plate)
	e.cooldownsMu.Lock()
	defer e.cooldownsMu.Unlock()
	if last, ok := e.plateCooldowns[key]; ok &&
		time.Since(last) < time.Duration(rule.PlateCooldownSec)*time.Second {
		return false
	}
	return true
}

func (e *SecurityRuleEngine) markPlateCooldown(rule domain.SecurityRule, plate string) {
	if rule.PlateCooldownSec <= 0 || strings.TrimSpace(plate) == "" {
		return
	}
	key := rule.ID.String() + "|" + textsearch.PlateNorm(plate)
	e.cooldownsMu.Lock()
	e.plateCooldowns[key] = time.Now()
	e.cooldownsMu.Unlock()
}

// actionPlaceholders — значения подстановок в текстах действий.
//
// Те же имена, что в озвучке, плюс {time_iso}: в теле вебхука для Home
// Assistant обычно нужен полный момент события, а не только «ЧЧ:ММ».
func actionPlaceholders(ev ruleEvent) map[string]string {
	return map[string]string{
		"camera":   ev.CameraName,
		"object":   ev.ObjectClass,
		"name":     ev.MatchedName,
		"plate":    ev.PlateText,
		"time":     ev.Time.Format("15:04"),
		"time_iso": ev.Time.Format(time.RFC3339),
		"detail":   ev.TriggerDetail,
	}
}

// renderActionText подставляет значения события в шаблон вида «{plate}».
//
// Это не шаблонизатор и не форматирование Go: подстановка ищется как есть,
// поэтому фигурные скобки в JSON-теле не ломаются, а строка без подстановок
// возвращается как есть.
func renderActionText(text string, values map[string]string) string {
	if text == "" || !strings.ContainsRune(text, '{') {
		return text
	}
	for k, v := range values {
		text = strings.ReplaceAll(text, "{"+k+"}", v)
	}
	return text
}

// urlValues — подстановки для вставки в адрес запроса.
//
// Значения кодируются как параметры запроса: имя камеры («на гараже») и
// номер, набранный кириллицей, — обычное дело, а неэкранированные
// не-ASCII байты в URL превращаются в ответ 400 от чужого сервера.
func urlValues(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = url.QueryEscape(v)
	}
	return out
}

// runHTTPAction выполняет HTTP-действие правила.
//
// Свой клиент на каждый вызов: у правила свой таймаут, а общий транспорт
// пришлось бы настраивать под самый строгий случай. Тело ответа читаем и
// выбрасываем — важно, что запрос дошёл, а за тело пусть отвечает
// получатель. Ошибка возвращается, чтобы движок записал её в журнал.
func runHTTPAction(act domain.SecurityHTTPAction, ev ruleEvent, ruleName string) error {
	method := strings.ToUpper(strings.TrimSpace(act.Method))
	if method == "" {
		method = http.MethodPost
	}
	values := actionPlaceholders(ev)
	// В адрес подставляем закодированные значения: имя камеры и номер
	// бывают кириллицей, а в URL допустимы только байты ASCII — иначе
	// сервер отвечает 400 (так и случилось с «на гараже» в {camera}).
	url := renderActionText(strings.TrimSpace(act.URL), urlValues(values))
	body := renderActionText(act.Body, values)

	var reader io.Reader
	if body != "" && method != http.MethodGet {
		reader = strings.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(actionTimeoutSec(act))*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	// Content-Type по умолчанию — JSON: и Home Assistant, и почти все
	// вебхуки ждут разбор тела как JSON.
	if body != "" && method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range act.Headers {
		req.Header.Set(k, renderActionText(v, values))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("внешний сервер ответил кодом %d", resp.StatusCode)
	}
	log.Info().Str("rule", ruleName).Str("method", method).Str("url", url).
		Int("status", resp.StatusCode).Msg("охрана: HTTP-действие выполнено")
	return nil
}

// actionTimeoutSec — таймаут HTTP-действия: по умолчанию 5 секунд.
//
// Событие охраны не должно зависать из-за недоступного внешнего сервера:
// 5 секунд — это уже заметная задержка, а дольше ждать смысла нет, потому
// что запрос уходит в своей горутине и результат никому не показывается.
func actionTimeoutSec(act domain.SecurityHTTPAction) int {
	if act.TimeoutSec <= 0 {
		return 5
	}
	if act.TimeoutSec > 60 {
		return 60
	}
	return act.TimeoutSec
}
