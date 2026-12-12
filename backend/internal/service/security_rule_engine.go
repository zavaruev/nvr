package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
	natspkg "github.com/nvr/backend/internal/nats"
	"github.com/nvr/backend/internal/notify"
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

	mu       sync.RWMutex
	rules    []domain.SecurityRule
	loadedAt time.Time
	// cooldowns — время последнего срабатывания по ключу «правило|камера».
	cooldownsMu sync.Mutex
	cooldowns   map[string]time.Time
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
		db:        db,
		security:  security,
		cooldowns: make(map[string]time.Time),
		grants:    make(map[string]time.Time),
		recent:    make(map[string]time.Time),
	}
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
		       match_types, actions, cooldown_sec, active, created_at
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
			&r.ObjectClasses, &r.MatchTypes, &actionsRaw, &r.CooldownSec,
			&r.Active, &r.CreatedAt); err != nil {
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

	actions, err := json.Marshal(rule.Actions)
	if err != nil {
		return domain.SecurityRule{}, err
	}

	if id == uuid.Nil {
		err = e.db.QueryRow(ctx, `
			INSERT INTO security_rules
				(name, mode_codes, zone_ids, source, object_classes, match_types,
				 actions, cooldown_sec, active)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9)
			RETURNING id, created_at`,
			rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, actions, rule.CooldownSec,
			rule.Active).Scan(&rule.ID, &rule.CreatedAt)
		if err != nil {
			return domain.SecurityRule{}, err
		}
	} else {
		_, err = e.db.Exec(ctx, `
			UPDATE security_rules
			SET name = $2, mode_codes = $3, zone_ids = $4, source = $5,
			    object_classes = $6, match_types = $7, actions = $8::jsonb,
			    cooldown_sec = $9, active = $10
			WHERE id = $1`,
			id, rule.Name, rule.ModeCodes, rule.ZoneIDs, rule.Source,
			rule.ObjectClasses, rule.MatchTypes, actions, rule.CooldownSec,
			rule.Active)
		if err != nil {
			return domain.SecurityRule{}, err
		}
		rule.ID = id
	}

	e.invalidate()
	return rule, nil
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
		CameraID:      ev.CameraID,
		CameraName:    ev.CameraName,
		ObjectClass:   ev.ObjectClass,
		MatchType:     ev.MatchType,
		TriggerType:   ev.TriggerType,
		TriggerDetail: ev.TriggerDetail,
		MatchedName:   ev.MatchedName,
		PlateText:     ev.PlateText,
		Snapshot:      ev.Snapshot,
		Time:          ev.Time,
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
	PlateText     string
	Snapshot      []byte
	Time          time.Time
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
	if mode.Code == domain.SecurityModeDisarmed {
		explicit := false
		for _, r := range rules {
			if containsStr(r.ModeCodes, domain.SecurityModeDisarmed) {
				explicit = true
				break
			}
		}
		if !explicit {
			return
		}
	}

	for _, rule := range rules {
		if !rule.Active || !ruleMatchesMode(rule, mode.Code) {
			continue
		}
		if !e.ruleMatchesEvent(rule, ev) {
			continue
		}
		if !e.cooldownAllows(rule, ev.CameraID) {
			continue
		}
		// Один внешний сигнал создаёт событие на каждой камере источника.
		// Без этой проверки правило, говорящее сразу на нескольких
		// динамиках, повторяло бы фразу столько раз, сколько камер.
		if !e.notSameEventTwice(rule, ev) {
			continue
		}
		e.markCooldown(rule, ev.CameraID)
		e.apply(ctx, rule, ev)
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

	if act.Webhook != nil {
		// Вебхуки уже отправляются подписчикам на каждое событие детекции;
		// отдельное действие оставлено под будущие сценарии и сейчас только
		// фиксируется в журнале, чтобы не выглядело «настроил и не работает».
		log.Debug().Str("rule", rule.Name).Str("event", act.Webhook.Event).
			Msg("охрана: действие webhook отмечено (используйте подписки вебхуков)")
	}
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
