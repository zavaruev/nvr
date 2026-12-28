package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
}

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
		       match_types, plate_patterns, plate_cooldown_sec, any_mode,
		       camera_ids, colors, directions, user_ids, weekdays, time_from, time_to,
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
			&r.ObjectClasses, &r.MatchTypes, &r.PlatePatterns, &r.PlateCooldownSec,
			&r.AnyMode, &r.CameraIDs, &r.Colors, &r.Directions, &r.UserIDs,
			&r.Weekdays, &r.TimeFrom, &r.TimeTo,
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
	case "", "detection", "acs", "external":
	default:
		return domain.SecurityRule{}, fmt.Errorf("неизвестный источник события %q", rule.Source)
	}
	if rule.Source == "" {
		rule.Source = "detection"
	}
	if rule.CooldownSec < 0 {
		rule.CooldownSec = 0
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
				 actions, cooldown_sec, active, directions, user_ids)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
			        $15::jsonb, $16, $17, $18, $19)
			RETURNING id, created_at`,
			rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, rule.PlatePatterns,
			rule.PlateCooldownSec, rule.AnyMode,
			rule.CameraIDs, rule.Colors, rule.Weekdays, rule.TimeFrom, rule.TimeTo,
			actions, rule.CooldownSec, rule.Active,
			rule.Directions, rule.UserIDs).Scan(&rule.ID, &rule.CreatedAt)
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
			    directions = $19, user_ids = $20
			WHERE id = $1`,
			id, rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, rule.PlatePatterns,
			rule.PlateCooldownSec, rule.AnyMode,
			rule.CameraIDs, rule.Colors, rule.Weekdays, rule.TimeFrom, rule.TimeTo,
			actions, rule.CooldownSec, rule.Active,
			rule.Directions, rule.UserIDs)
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
		CameraID:        ev.CameraID,
		CameraName:      ev.CameraName,
		ObjectClass:     ev.ObjectClass,
		MatchType:       ev.MatchType,
		TriggerType:     ev.TriggerType,
		TriggerDetail:   ev.TriggerDetail,
		MatchedName:     ev.MatchedName,
		MatchedUserID:   ev.MatchedUserID,
		MatchedUserName: ev.MatchedUserName,
		Crossing:        ev.Crossing,
		PlateText:       ev.PlateText,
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
	CameraID      uuid.UUID
	CameraName    string
	ControllerID  uuid.UUID
	ObjectClass   string
	MatchType     string
	TriggerType   string
	TriggerDetail string
	MatchedName   string
	// MatchedUserID и MatchedUserName — пользователь сервера, к которому
	// привязан распознанный номер в справочнике номеров. nil — номер
	// в справочнике есть, но к учётной записи не привязан (или событие
	// не про номер).
	MatchedUserID   *uuid.UUID
	MatchedUserName string
	// Crossing — направление пересечения линии камеры (forward/backward).
	// Пусто — событие не про пересечение линии либо у камеры не включена
	// линия.
	Crossing  string
	PlateText string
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
		if !e.ruleMatchesEvent(rule, ev) {
			continue
		}
		if !e.cooldownAllows(rule, ev.CameraID) {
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

// ruleMatchesEvent проверяет условия события: источник, класс, справочник,
// зону.
func (e *SecurityRuleEngine) ruleMatchesEvent(rule domain.SecurityRule, ev ruleEvent) bool {
	// Источник: внешние сигналы приходят с классом external.
	source := "detection"
	switch ev.ObjectClass {
	case domain.ObjectClassExternal:
		source = "external"
	case domain.ObjectClassACS:
		source = "acs"
	}
	if rule.Source != "" && rule.Source != source {
		return false
	}

	// У СКУД класса объекта нет, зато есть условия доступа, и они лежат
	// в том же поле MatchTypes: набор полей у правил общий, а в
	// интерфейсе для источника «СКУД» показываются условия доступа.
	if ev.ACS != nil {
		if !e.acsConditionsMatch(rule, *ev.ACS) {
			return false
		}
	} else {
		if len(rule.ObjectClasses) > 0 && !containsStr(rule.ObjectClasses, ev.ObjectClass) {
			return false
		}
		if len(rule.MatchTypes) > 0 && !containsStr(rule.MatchTypes, ev.MatchType) {
			return false
		}
	}

	// Условие по номеру. Пустой список — реакции на конкретные номера нет.
	// Без текста номера (человек, машина без чтения) условие не выполнено:
	// иначе правило «А123ВС77 → открыть ворота» срабатывало бы на любого.
	if len(rule.PlatePatterns) > 0 && !plateMatchesAny(ev.PlateText, rule.PlatePatterns) {
		return false
	}

	// Камеры сценария: пусто — любая. Сравнение по ID, а не по имени:
	// камеру могут переименовать, а событие остаётся её.
	if len(rule.CameraIDs) > 0 && (ev.CameraID == uuid.Nil || !containsUUID(rule.CameraIDs, ev.CameraID)) {
		return false
	}

	// Цвет объекта: «белая машина» — это цвет из детекции (white), а не
	// номер. Сравниваем без учёта регистра и с обоими полями: общий color
	// пишет детектор, vehicle_color — модель атрибутов машины.
	if len(rule.Colors) > 0 && !colorMatchesAny(ev.Color, ev.VehicleColor, rule.Colors) {
		return false
	}

	// Направление пересечения линии: пусто в правиле — не важно. Событие без
	// направления (линия на камере не нарисована либо детектор не прислал
	// crossing) условие не выполняет: лучше не сработать, чем открыть ворота
	// не в ту сторону.
	if len(rule.Directions) > 0 && !containsStr(rule.Directions, ev.Crossing) {
		return false
	}

	// Пользователь сервера, к которому привязан номер: «приехал пользователь
	// Катя» — без перечисления её номеров в шаблоне. Номер есть в
	// справочнике, но без привязки — условие не выполнено.
	if len(rule.UserIDs) > 0 {
		if ev.MatchedUserID == nil || !containsUUID(rule.UserIDs, *ev.MatchedUserID) {
			return false
		}
	}

	// Окно времени и дни недели — по местному времени сервера: оператор
	// задаёт «с 8 до 20 по будням» в том же часовом поясе, в котором живёт.
	if !ruleTimeMatches(rule, ev.Time) {
		return false
	}

	if len(rule.ZoneIDs) > 0 {
		zones, err := e.security.Zones(context.Background())
		if err != nil {
			return false
		}
		if !zoneHit(rule, ev, zones) {
			return false
		}
	}
	return true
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
			trigger := domain.TriggerObject
			switch ev.ObjectClass {
			case domain.ObjectClassExternal:
				trigger = domain.TriggerExternal
			case domain.ObjectClassACS:
				trigger = domain.TriggerACS
			}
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
		card := ""
		if ev.ACS != nil {
			card = ev.ACS.CardNumber
		}
		text := RenderSpeakText(act.Speak.Text, map[string]string{
			"camera": ev.CameraName,
			"object": ev.ObjectClass,
			"name":   ev.MatchedName,
			"user":   ev.MatchedUserName,
			"card":   card,
			"plate":  ev.PlateText,
			"time":   ev.Time.Format("15:04"),
			"detail": ev.TriggerDetail,
		})
		delay := time.Duration(act.Speak.DelaySec) * time.Second
		if err := e.speak.SpeakMany(ctx, cameras, text, act.Speak.Voice, act.Speak.Repeat, delay); err != nil {
			log.Warn().Err(err).Str("rule", rule.Name).Msg("охрана: озвучка не выполнена")
		}
	}

	if act.Notify != nil && e.notifier != nil {
		detail := act.Notify.Detail
		if detail == "" {
			detail = ev.TriggerDetail
		}
		e.notifier.Notify(ctx, notify.Event{
			Type:       ev.TriggerType,
			CameraID:   ev.CameraID,
			CameraName: ev.CameraName,
			Detail:     rule.Name + ": " + detail,
			Class:      ev.ObjectClass,
			Time:       ev.Time,
			Snapshot:   ev.Snapshot,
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
