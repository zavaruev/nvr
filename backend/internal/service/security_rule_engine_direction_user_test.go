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
	if !e.ruleMatchesEvent(rule, ruleEvent{ObjectClass: "car", Crossing: "forward"}) {
		t.Error("пересечение вперёд должно подходить под условие «вперёд»")
	}
	if e.ruleMatchesEvent(rule, ruleEvent{ObjectClass: "car", Crossing: "backward"}) {
		t.Error("пересечение назад не должно подходить под условие «вперёд»")
	}
	if e.ruleMatchesEvent(rule, ruleEvent{ObjectClass: "car"}) {
		t.Error("событие без направления не должно подходить под условие по направлению")
	}

	// Без условия по направлению событие без crossing проходит: обычная
	// детекция объекта линию не пересекает и направления не имеет.
	any := domain.SecurityRule{Source: "detection"}
	if !e.ruleMatchesEvent(any, ruleEvent{ObjectClass: "car"}) {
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

	if !e.ruleMatchesEvent(rule, ruleEvent{
		ObjectClass: "plate", PlateText: "E217HY147", MatchedUserID: &katya,
	}) {
		t.Error("номер пользователя должен подходить под условие по пользователю")
	}
	if e.ruleMatchesEvent(rule, ruleEvent{
		ObjectClass: "plate", PlateText: "K136TK147", MatchedUserID: &other,
	}) {
		t.Error("номер другого пользователя не должен подходить")
	}
	if e.ruleMatchesEvent(rule, ruleEvent{ObjectClass: "plate", PlateText: "A000AA77"}) {
		t.Error("номер без привязки к пользователю не должен подходить")
	}

	// Пустой список пользователей — условие не задано.
	any := domain.SecurityRule{Source: "detection"}
	if !e.ruleMatchesEvent(any, ruleEvent{ObjectClass: "plate", PlateText: "A000AA77"}) {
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
