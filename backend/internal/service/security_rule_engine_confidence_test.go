package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
)

// Условие по уверенности детекции.
//
// Зачем оно: 30.12.2026 сценарий «himik лицо» открыл калитку по лицу в
// кадре размером 14×24 пикселя — детектор оценил его в 0.58, совпадение со
// справочником в 0.40, и этого хватило. Порог детекции общий на всё и
// сценарию не годится: открывать дверь можно только по уверенному кадру.
func TestRuleMatchesMinConfidence(t *testing.T) {
	e := acsTestEngine(t)
	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"face"},
		MinConfidence: 0.7,
	}

	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "face", Confidence: 0.58}) {
		t.Error("слабая детекция 0.58 не должна проходить порог 0.7")
	}
	if !e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "face", Confidence: 0.85}) {
		t.Error("уверенная детекция 0.85 должна проходить порог 0.7")
	}
	// Событие без уверенности (СКУД, внешний сигнал): ноль меньше любого
	// порога, и правило с порогом на такие события не срабатывает.
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "face"}) {
		t.Error("событие без уверенности не должно проходить порог")
	}

	// Ноль — условие не задано, проходит что угодно.
	any := domain.SecurityRule{Source: "detection", ObjectClasses: []string{"face"}}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "face", Confidence: 0.1}) {
		t.Error("без порога уверенности должна проходить любая детекция")
	}
}

// Условие по похожести совпадения со справочником: «это himik, а не
// похожий на него человек». У события без опознанной записи условие не
// выполнено — «похожесть» у неопознанного лица не считается вовсе.
func TestRuleMatchesMinSimilarity(t *testing.T) {
	e := acsTestEngine(t)
	himik := uuid.New()
	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"face"},
		MatchTypes:    []string{"known"},
		MinSimilarity: 0.5,
	}

	weak := ruleEvent{ObjectClass: "face", MatchType: "known", MatchedID: himik, Similarity: 0.4}
	if e.ruleMatchesBool(rule, weak) {
		t.Error("похожесть 0.40 не должна проходить порог 0.5")
	}
	sure := ruleEvent{ObjectClass: "face", MatchType: "known", MatchedID: himik, Similarity: 0.78}
	if !e.ruleMatchesBool(rule, sure) {
		t.Error("похожесть 0.78 должна проходить порог 0.5")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "face", MatchType: "unknown"}) {
		t.Error("неопознанное лицо условие по похожести не выполняет")
	}

	any := domain.SecurityRule{Source: "detection", ObjectClasses: []string{"face"}}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "face", MatchType: "known", MatchedID: himik}) {
		t.Error("без порога похожести совпадение с нулевой похожестью должно проходить")
	}
}

// Что сценарий сделал — записывается в историю понятными ключами, а не
// готовым текстом: подписи и переводы живут в интерфейсе.
func TestRuleHitActions(t *testing.T) {
	rule := domain.SecurityRule{
		Actions: domain.SecurityActions{
			Speak:    &domain.SecuritySpeakAction{Text: "{name} у калитки"},
			Notify:   &domain.SecurityNotifyAction{Detail: "пришёл {name}", Channels: []string{"telegram"}},
			OpenDoor: &domain.SecurityOpenDoorAction{DoorID: "калитка"},
			PTZ:      &domain.SecurityPTZAction{Preset: "ворота"},
		},
	}
	got := ruleHitActions(rule, ruleEvent{MatchedName: "himik", Time: time.Now()})

	if got["speak"] != "himik у калитки" {
		t.Errorf("фраза озвучки: получено %q", got["speak"])
	}
	if got["notify"] != "пришёл himik" {
		t.Errorf("текст уведомления: получено %q", got["notify"])
	}
	if got["notify_channels"] != "telegram" {
		t.Errorf("каналы уведомления: получено %q", got["notify_channels"])
	}
	if got["open_door"] != "калитка" {
		t.Errorf("дверь: получено %q", got["open_door"])
	}
	if !strings.Contains(got["ptz"], "ворота") {
		t.Errorf("пресет PTZ: получено %q", got["ptz"])
	}

	// Правило без действий даёт пустую карту, а не запись с пустыми
	// значениями: история должна показывать, что сценарий ничего не сделал.
	empty := ruleHitActions(domain.SecurityRule{}, ruleEvent{})
	if len(empty) != 0 {
		t.Errorf("без действий ожидалась пустая карта, получено %v", empty)
	}
}
