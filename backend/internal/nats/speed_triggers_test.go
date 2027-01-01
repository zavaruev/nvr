package nats

import (
	"testing"

	"github.com/nvr/backend/internal/domain"
)

// Замер скорости машины — отдельный триггер и главный в событии.
//
// Он идёт первым, потому что в уведомлении и вебхуке именно главный
// триггер становится причиной: «машина 73 км/ч» куда полезнее, чем
// «обнаружена машина». Вторым остаётся класс объекта, чтобы старые
// сценарии по классу не сломались.
func TestTriggersForSpeed(t *testing.T) {
	s := &DetectionSubscriber{}
	ev := &DetectionEvent{
		ObjectClass: "car",
		Metadata:    map[string]any{"speed_kmh": 73.4, "speed_dir": "forward"},
	}

	triggers := s.triggersFor(ev, domain.MatchResult{Type: domain.MatchUnknown})

	if len(triggers) != 2 {
		t.Fatalf("ожидалось 2 триггера, получено %d: %+v", len(triggers), triggers)
	}
	if triggers[0].Type != domain.TriggerSpeed {
		t.Errorf("главный триггер: получено %q, ожидалось %q", triggers[0].Type, domain.TriggerSpeed)
	}
	// Подробность — число с единицами: именно она попадёт в текст
	// уведомления, и без «км/ч» там было бы просто «73».
	if triggers[0].Detail != "73 км/ч" {
		t.Errorf("подробность: получено %q, ожидалось «73 км/ч»", triggers[0].Detail)
	}
	if triggers[1].Type != domain.TriggerObject || triggers[1].Detail != "car" {
		t.Errorf("второй триггер: получено %+v", triggers[1])
	}
}

// Ноль и отсутствие замера не должны давать триггер скорости: иначе
// каждое обычное событие машины стало бы «скоростью 0 км/ч».
func TestTriggersForNoSpeed(t *testing.T) {
	s := &DetectionSubscriber{}
	cases := []map[string]any{
		nil,
		{"speed_kmh": 0},
		{"speed_kmh": 0.0},
		{"speed_dir": "forward"},
		{"color": "white"},
	}
	for _, meta := range cases {
		ev := &DetectionEvent{ObjectClass: "car", Metadata: meta}
		triggers := s.triggersFor(ev, domain.MatchResult{Type: domain.MatchUnknown})
		if len(triggers) != 1 || triggers[0].Type != domain.TriggerObject {
			t.Errorf("метаданные %+v: ожидался только триггер объекта, получено %+v", meta, triggers)
		}
	}
}

// Вид события: замер скорости — «speed», а не «object», иначе фильтр
// «покажи замеры» его не находил бы. При этом обычная машина с цветом
// остаётся объектом.
func TestEventKindSpeed(t *testing.T) {
	if got := domain.EventKindFor("car", map[string]any{"speed_kmh": 61.5}); got != domain.EventKindSpeed {
		t.Errorf("замер скорости: получено %q, ожидалось %q", got, domain.EventKindSpeed)
	}
	if got := domain.EventKindFor("car", map[string]any{"color": "white"}); got != domain.EventKindObject {
		t.Errorf("обычная машина: получено %q, ожидалось %q", got, domain.EventKindObject)
	}
	// Пересечение линии остаётся линией: у него свой фильтр.
	if got := domain.EventKindFor("person", map[string]any{"crossing": "forward"}); got != domain.EventKindLine {
		t.Errorf("пересечение линии: получено %q, ожидалось %q", got, domain.EventKindLine)
	}
}
