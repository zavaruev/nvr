package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Условие по направлению пересечения линии: «заехал во двор» и «выехал со
// двора» на одной камере различаются только им. Событие без направления
// (линия не нарисована или детектор не прислал crossing) условие не
// выполняет — иначе сценарий открывал бы ворота на любой проход.
func TestRuleMatchesDirection(t *testing.T) {
	e := acsTestEngine(t)

	rule := domain.SecurityRule{Source: "detection", Directions: []string{"forward"}}
	if !e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car", Crossing: "forward"}) {
		t.Error("пересечение вперёд должно подходить под условие «вперёд»")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car", Crossing: "backward"}) {
		t.Error("пересечение назад не должно подходить под условие «вперёд»")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car"}) {
		t.Error("событие без направления не должно подходить под условие по направлению")
	}

	// Без условия по направлению событие без crossing проходит: обычная
	// детекция объекта линию не пересекает и направления не имеет.
	any := domain.SecurityRule{Source: "detection"}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "car"}) {
		t.Error("без условия по направлению событие должно подходить")
	}
}

// Условие по пользователю сервера: срабатывает, только если распознанный
// номер в справочнике привязан к выбранному пользователю. Номер без
// привязки — не «приехал никто», а «условие не выполнено».
func TestRuleMatchesPlateUser(t *testing.T) {
	e := acsTestEngine(t)
	katya := uuid.New()
	other := uuid.New()

	rule := domain.SecurityRule{Source: "detection", UserIDs: []uuid.UUID{katya}}

	if !e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "plate", PlateText: "E217HY147", MatchedUserID: &katya,
	}) {
		t.Error("номер пользователя должен подходить под условие по пользователю")
	}
	if e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "plate", PlateText: "K136TK147", MatchedUserID: &other,
	}) {
		t.Error("номер другого пользователя не должен подходить")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "plate", PlateText: "A000AA77"}) {
		t.Error("номер без привязки к пользователю не должен подходить")
	}

	// Пустой список пользователей — условие не задано.
	any := domain.SecurityRule{Source: "detection"}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "plate", PlateText: "A000AA77"}) {
		t.Error("без условия по пользователю номер должен подходить")
	}
}

// Нормализация направлений при сохранении: мусор отбрасывается, дубли
// сжимаются, регистр и пробелы не важны.
func TestNormalizeDirections(t *testing.T) {
	got := normalizeDirections([]string{" Forward ", "backward", "forward", "вперёд", ""})
	want := []string{"forward", "backward"}
	if len(got) != len(want) {
		t.Fatalf("ожидалось %v, получено %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ожидалось %v, получено %v", want, got)
			break
		}
	}
}

// TestRuleMatchesPlatePrefixStaysExact — живой случай сценария «катя финик
// открытие ворот откатных»: в поле номеров было написано «E217HY» без «*»,
// и сценарий не срабатывал ни разу, хотя номер E217HY147 распознавался.
// Без звёздочки шаблон обязан совпасть целиком, поэтому префикс номера
// нужно задавать как «E217HY*». Тест держит это правило вместе с остальными
// условиями того сценария: known + привязка номера к пользователю.
func TestRuleMatchesPlatePrefixStaysExact(t *testing.T) {
	e := acsTestEngine(t)
	katya := uuid.New()

	// Как в сценарии после исправления шаблона.
	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"plate"},
		MatchTypes:    []string{"known"},
		PlatePatterns: []string{"E217HY*"},
		UserIDs:       []uuid.UUID{katya},
	}
	known := ruleEvent{
		ObjectClass: "plate", PlateText: "E217HY147",
		MatchType: "known", MatchedUserID: &katya,
	}
	if !e.ruleMatchesBool(rule, known) {
		t.Error("известный номер кати E217HY147 должен подходить под шаблон E217HY*")
	}

	// Та же ошибка OCR, что была на камере «забор»: 167 вместо 147.
	// Номер не найден в справочнике — условие «есть в базе» не выполнено,
	// даже если шаблон-префикс его пропускает.
	misread := ruleEvent{
		ObjectClass: "plate", PlateText: "E217HY167", MatchType: "unknown",
	}
	if e.ruleMatchesBool(rule, misread) {
		t.Error("ошибочно прочитанный номер не должен открывать ворота")
	}

	// Номер из справочника, но без привязки к пользователю.
	orphan := ruleEvent{
		ObjectClass: "plate", PlateText: "E217HY147", MatchType: "known",
	}
	if e.ruleMatchesBool(rule, orphan) {
		t.Error("номер без привязки к пользователю не должен подходить")
	}

	// Тот самый капкан: шаблон без «*» не совпадает с полным номером.
	exact := rule
	exact.PlatePatterns = []string{"E217HY"}
	if e.ruleMatchesBool(exact, known) {
		t.Error("шаблон без «*» не должен совпадать с E217HY147 — только целиком")
	}
}
