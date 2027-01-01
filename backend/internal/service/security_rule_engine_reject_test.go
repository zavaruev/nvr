package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// ruleMatchesBool — «событие подходит правилу» для тестов: сам движок
// возвращает список причин отказа ради диагностики «почему не сработало».
func (e *SecurityRuleEngine) ruleMatchesBool(rule domain.SecurityRule, ev ruleEvent) bool {
	return len(e.ruleMatchesEvent(rule, ev)) == 0
}

// TestRuleRejectExplainsThresholds проверяет, что отказ по порогу объясняется
// числами: именно этого не хватало в разборе «лицо распознали, а сценарий
// не сработал».
func TestRuleRejectExplainsThresholds(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	rule := domain.SecurityRule{
		ID:            uuid.New(),
		Name:          "himik лицо",
		Source:        "detection",
		ObjectClasses: []string{"face"},
		MatchTypes:    []string{"known"},
		MinConfidence: 0.65,
		MinSimilarity: 0.50,
	}
	ev := ruleEvent{
		ObjectClass: "face",
		MatchType:   "known",
		MatchedID:   uuid.New(),
		MatchedName: "himik",
		Confidence:  0.62,
		Similarity:  0.45,
	}
	fails := e.ruleMatchesEvent(rule, ev)
	if len(fails) != 2 {
		t.Fatalf("ожидались две причины отказа, получено %d: %v", len(fails), fails)
	}
	keys := map[string]string{}
	for _, f := range fails {
		keys[f.key] = f.detail
	}
	if !strings.Contains(keys["confidence"], "0.62") || !strings.Contains(keys["confidence"], "0.65") {
		t.Errorf("причина по уверенности без чисел: %q", keys["confidence"])
	}
	if !strings.Contains(keys["similarity"], "0.45") || !strings.Contains(keys["similarity"], "0.50") {
		t.Errorf("причина по похожести без чисел: %q", keys["similarity"])
	}
}

// TestRuleRejectStoredOnlyNearMiss проверяет фильтр журнала пропусков:
// в него попадают только «почти подошедшие» события, а событие с другой
// камеры — нет: иначе объяснение тонуло бы в чужих событиях.
func TestRuleRejectStoredOnlyNearMiss(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	rule := domain.SecurityRule{
		ID:            uuid.New(),
		Name:          "himik лицо",
		Source:        "detection",
		ObjectClasses: []string{"face"},
		CameraIDs:     []uuid.UUID{uuid.New()},
		MinConfidence: 0.65,
	}
	otherCam := ruleEvent{
		CameraID:    uuid.New(),
		CameraName:  "на гараже",
		ObjectClass: "face",
		Confidence:  0.62,
	}
	e.noteReject(rule, otherCam, e.ruleMatchesEvent(rule, otherCam))
	if got := e.Rejects(rule.ID, 10); len(got) != 0 {
		t.Fatalf("пропуск по чужой камере попал в журнал: %+v", got)
	}

	near := ruleEvent{
		CameraID:    rule.CameraIDs[0],
		CameraName:  "домофон",
		ObjectClass: "face",
		MatchedName: "himik",
		Confidence:  0.62,
		Time:        time.Now(),
	}
	e.noteReject(rule, near, e.ruleMatchesEvent(rule, near))
	got := e.Rejects(rule.ID, 10)
	if len(got) != 1 {
		t.Fatalf("почти подошедшее событие не попало в журнал: %+v", got)
	}
	if got[0].CameraName != "домофон" || got[0].MatchedName != "himik" {
		t.Errorf("запись пропуска без подробностей события: %+v", got[0])
	}
	if !strings.Contains(got[0].Detail, "0.62") {
		t.Errorf("подробность пропуска без числа: %q", got[0].Detail)
	}
	if len(e.Rejects(uuid.New(), 10)) != 0 {
		t.Error("журнал отдал пропуски другого правила")
	}
}

// TestRuleRejectCooldown проверяет, что пауза тоже объясняется: сценарий
// подходил, но не сработал из-за cooldown — частая причина «почему молчит».
func TestRuleRejectCooldown(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	rule := domain.SecurityRule{ID: uuid.New(), Name: "p", CooldownSec: 30}
	e.noteReject(rule, ruleEvent{CameraName: "домофон"}, []ruleReject{{
		key:    "cooldown",
		detail: "пауза между срабатываниями: 30 с",
	}})
	got := e.Rejects(rule.ID, 10)
	if len(got) != 1 || !strings.Contains(got[0].Detail, "30") {
		t.Fatalf("пауза не записана в журнал пропусков: %+v", got)
	}
}

// TestRuleRejectFaceMismatch проверяет разбор случая 31.12.2026: лицо himik
// распознали на своей камере, но его идентификатора не было в списке лиц
// сценария (остались удалённые эталоны). Такой отказ обязан быть виден.
func TestRuleRejectFaceMismatch(t *testing.T) {
	e := NewSecurityRuleEngine(nil, nil)
	camera := uuid.New()
	rule := domain.SecurityRule{
		ID:            uuid.New(),
		Name:          "himik лицо",
		Source:        "detection",
		ObjectClasses: []string{"face"},
		MatchTypes:    []string{"known"},
		CameraIDs:     []uuid.UUID{camera},
		FaceIDs:       []uuid.UUID{uuid.New()},
	}
	ev := ruleEvent{
		CameraID:    camera,
		CameraName:  "домофон",
		ObjectClass: "face",
		MatchType:   "known",
		MatchedID:   uuid.New(),
		MatchedName: "himik",
		Confidence:  0.79,
		Time:        time.Now(),
	}
	e.noteReject(rule, ev, e.ruleMatchesEvent(rule, ev))
	got := e.Rejects(rule.ID, 10)
	if len(got) != 1 {
		t.Fatalf("отказ по лицу не попал в журнал пропусков: %+v", got)
	}
	if !strings.Contains(got[0].Detail, "himik") {
		t.Errorf("в подробности отказа нет распознанной записи: %q", got[0].Detail)
	}
	if got[0].Confidence != 0.79 {
		t.Errorf("в записи пропуска нет уверенности события: %+v", got[0])
	}
}
