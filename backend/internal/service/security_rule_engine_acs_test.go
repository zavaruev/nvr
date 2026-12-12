package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Условия СКУД — единственное место, где правило отличает «проход по
// своей карте» от «приложили чужую». Ошибка здесь означает либо тишину
// при взломе, либо уведомление на каждый законный проход.

func acsTestEngine(t *testing.T) *SecurityRuleEngine {
	t.Helper()
	// db намеренно nil: проверка карты по справочнику без базы считает
	// карту неизвестной, и остальные условия можно проверять отдельно.
	return NewSecurityRuleEngine(nil, nil)
}

func TestACSUnknownCard(t *testing.T) {
	e := acsTestEngine(t)
	rule := domain.SecurityRule{Source: "acs", MatchTypes: []string{"unknown_card"}}

	unknown := domain.ACSEvent{
		EventType:    "access_denied",
		CardNumber:   "5:1234",
		ControllerID: uuid.New(),
	}
	if !e.acsConditionsMatch(rule, unknown) {
		t.Error("отказ по неизвестной карте должен подходить под условие")
	}

	// Событие без карты — не «неизвестная карта»: так приходит взлом
	// двери и нажатие кнопки выхода.
	noCard := domain.ACSEvent{EventType: "door_forced", ControllerID: uuid.New()}
	if e.acsConditionsMatch(rule, noCard) {
		t.Error("событие без карты не должно считаться неизвестной картой")
	}
}

func TestACSDoorWithoutAccess(t *testing.T) {
	e := acsTestEngine(t)
	rule := domain.SecurityRule{Source: "acs", MatchTypes: []string{"door_without_access"}}
	ctrlID := uuid.New()
	base := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)

	forced := domain.ACSEvent{
		EventType:    "door_forced",
		ControllerID: ctrlID,
		DoorID:       "1",
		Timestamp:    base,
	}
	if !e.acsConditionsMatch(rule, forced) {
		t.Error("взлом без предшествующего прохода — это «дверь без доступа»")
	}

	// Законный проход за 10 секунд до взлома: дверь придержали, это не
	// тревога.
	e.rememberGrant(domain.ACSEvent{
		EventType:    "access_granted",
		ControllerID: ctrlID,
		DoorID:       "1",
		Timestamp:    base.Add(-10 * time.Second),
	})
	if e.acsConditionsMatch(rule, forced) {
		t.Error("после законного прохода взломом это не считается")
	}

	// Через минуту проход уже не оправдывает открытие двери.
	late := forced
	late.Timestamp = base.Add(60 * time.Second)
	if !e.acsConditionsMatch(rule, late) {
		t.Error("через минуту после прохода открытие снова подозрительное")
	}
}

// Тип события как условие: «реагировать только на отказ в доступе».
func TestACSEventTypeCondition(t *testing.T) {
	e := acsTestEngine(t)
	rule := domain.SecurityRule{Source: "acs", MatchTypes: []string{"access_denied"}}

	if !e.acsConditionsMatch(rule, domain.ACSEvent{EventType: "access_denied"}) {
		t.Error("тип события должен совпадать")
	}
	if e.acsConditionsMatch(rule, domain.ACSEvent{EventType: "access_granted"}) {
		t.Error("другой тип события не должен совпадать")
	}

	// Пустой список условий — любое событие доступа.
	any := domain.SecurityRule{Source: "acs"}
	if !e.acsConditionsMatch(any, domain.ACSEvent{EventType: "door_open"}) {
		t.Error("без условий подходит любое событие доступа")
	}
}

// Проход в зону определяется и по контроллеру: у события доступа камеры
// может не быть вовсе.
func TestZoneMatchesByController(t *testing.T) {
	zones := []domain.SecurityZone{{
		ID:            uuid.New(),
		ControllerIDs: []uuid.UUID{uuid.MustParse("11111111-1111-1111-1111-111111111111")},
	}}
	rule := domain.SecurityRule{ZoneIDs: []uuid.UUID{zones[0].ID}}

	ev := ruleEvent{
		ObjectClass:  domain.ObjectClassACS,
		ControllerID: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
	}
	if !zoneHit(rule, ev, zones) {
		t.Error("событие контроллера из зоны должно попадать в неё")
	}

	other := ev
	other.ControllerID = uuid.New()
	if zoneHit(rule, other, zones) {
		t.Error("контроллер вне зоны не должен попадать в неё")
	}
}
