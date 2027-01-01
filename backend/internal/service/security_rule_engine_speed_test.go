package service

import (
	"testing"
	"time"

	"github.com/nvr/backend/internal/domain"
)

// Условие сценария по скорости машины: «быстрее 60 км/ч — прислать видео»,
// «медленнее 10 — позвать охрану».
//
// Проверяем три границы: порог срабатывает, событие без замера условие НЕ
// выполняет (иначе «быстрее 60» срабатывало бы на любое событие машины, а
// «медленнее 10» — на каждого пешехода), и нулевые границы означают
// «условия нет».
func TestRuleMatchesSpeed(t *testing.T) {
	e := acsTestEngine(t)

	// Превышение: только нижняя граница.
	fast := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"car"},
		MinSpeedKMH:   60,
	}
	if e.ruleMatchesBool(fast, ruleEvent{ObjectClass: "car", SpeedKMH: 40}) {
		t.Error("40 км/ч не должно проходить порог 60")
	}
	if !e.ruleMatchesBool(fast, ruleEvent{ObjectClass: "car", SpeedKMH: 73}) {
		t.Error("73 км/ч должно проходить порог 60")
	}
	if e.ruleMatchesBool(fast, ruleEvent{ObjectClass: "car"}) {
		t.Error("событие машины без замера не должно проходить условие по скорости")
	}

	// Медленная езда: только верхняя граница.
	slow := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"car"},
		MaxSpeedKMH:   10,
	}
	if !e.ruleMatchesBool(slow, ruleEvent{ObjectClass: "car", SpeedKMH: 6}) {
		t.Error("6 км/ч должно проходить верхнюю границу 10")
	}
	if e.ruleMatchesBool(slow, ruleEvent{ObjectClass: "car", SpeedKMH: 30}) {
		t.Error("30 км/ч не должно проходить верхнюю границу 10")
	}
	if e.ruleMatchesBool(slow, ruleEvent{ObjectClass: "car"}) {
		t.Error("без замера условие «медленнее 10» не выполнено")
	}
	if e.ruleMatchesBool(slow, ruleEvent{ObjectClass: "person"}) {
		t.Error("пешеход (нет замера) не должен подходить под «медленнее 10»")
	}

	// Диапазон: «въехал в двор быстрее 5, но не быстрее 30».
	rng := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"car"},
		MinSpeedKMH:   5,
		MaxSpeedKMH:   30,
	}
	if e.ruleMatchesBool(rng, ruleEvent{ObjectClass: "car", SpeedKMH: 40}) {
		t.Error("40 км/ч выше верхней границы диапазона")
	}
	if !e.ruleMatchesBool(rng, ruleEvent{ObjectClass: "car", SpeedKMH: 18}) {
		t.Error("18 км/ч внутри диапазона 5..30")
	}

	// Нули: условия по скорости нет, проходит любое событие класса.
	any := domain.SecurityRule{Source: "detection", ObjectClasses: []string{"car"}}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "car"}) {
		t.Error("без границ скорости условие не должно ограничивать")
	}
}

// Направление проезда по рубежам работает тем же условием «направление»,
// что и пересечение линии: у замера скорости своего поля в сценарии нет.
func TestRuleMatchesSpeedDirection(t *testing.T) {
	e := acsTestEngine(t)
	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"car"},
		Directions:    []string{"forward"},
	}
	if !e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car", SpeedKMH: 50, SpeedDir: "forward"}) {
		t.Error("прямой проезд должен проходить условие «вперёд»")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car", SpeedKMH: 50, SpeedDir: "backward"}) {
		t.Error("обратный проезд не должен проходить условие «вперёд»")
	}
	// Событие без направления (обычная детекция машины) условие не выполняет.
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "car"}) {
		t.Error("событие без направления не должно проходить условие направления")
	}
}

// В тексте уведомления должна быть подстановка {speed}: «{camera}: {speed} км/ч»
// без неё оператор видел бы «кухня:  км/ч».
func TestRulePlaceholdersSpeed(t *testing.T) {
	ev := ruleEvent{
		CameraName:    "въезд",
		ObjectClass:   "car",
		SpeedKMH:      73.4,
		TriggerDetail: "73 км/ч · car",
		Time:          time.Date(2027, 1, 1, 12, 30, 0, 0, time.UTC),
	}
	got := RenderNotifyText("{camera}: {speed} км/ч", rulePlaceholders(ev))
	if got != "въезд: 73 км/ч" {
		t.Errorf("получено %q, ожидалось «въезд: 73 км/ч»", got)
	}
	// Без замера подстановка пустая, а не «0»: «0 км/ч» выглядело бы
	// измерением, которого не было.
	if v := rulePlaceholders(ruleEvent{CameraName: "кухня"})["speed"]; v != "" {
		t.Errorf("без замера скорость должна быть пустой, получено %q", v)
	}
}

// Подробность сработки и триггер клипа: у замера скорости главное — число,
// а запись, вызванная сценарием «быстрее 60», помечается своим триггером.
func TestRuleSpeedDetailAndClipTrigger(t *testing.T) {
	ev := ruleEvent{
		CameraName:  "въезд",
		ObjectClass: "car",
		SpeedKMH:    73.4,
	}
	if got := ruleTriggerDetail(ev); got != "въезд · 73 км/ч · car" {
		t.Errorf("подробность сработки: получено %q", got)
	}
	if got := ruleClipTriggerFor(ev); got != domain.TriggerSpeed {
		t.Errorf("триггер клипа: получено %q, ожидалось %q", got, domain.TriggerSpeed)
	}
	// Обычная машина без замера остаётся «объектами».
	if got := ruleClipTriggerFor(ruleEvent{ObjectClass: "car"}); got != domain.TriggerObject {
		t.Errorf("без замера: получено %q, ожидалось %q", got, domain.TriggerObject)
	}
}
