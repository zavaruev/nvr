package nats

import (
	"context"
	"testing"
)

// stubVehiclePolicy — настройка приёма атрибутов машины для тестов.
type stubVehiclePolicy struct {
	enabled       bool
	minConfidence float64
}

func (s stubVehiclePolicy) VehicleAttributes(context.Context) (bool, float64) {
	return s.enabled, s.minConfidence
}

// TestFilterVehicleAttributes проверяет правила приёма атрибутов машины.
//
// Случаи взяты из живого поведения: выключенный приём обязан убрать
// атрибуты целиком (иначе «не принимаем» — неправда, они остаются в журнале
// и в поиске), а порог уверенности — отбрасывать группу целиком, потому что
// марка без года читается как ошибка распознавания.
func TestFilterVehicleAttributes(t *testing.T) {
	meta := map[string]any{
		"plate_text":               "А123ВС77",
		"color":                    "red",
		"vehicle_make":             "Toyota",
		"vehicle_model":            "Corolla",
		"vehicle_body":             "Sedan",
		"vehicle_make_confidence":  0.8,
		"vehicle_color":            "white",
		"vehicle_color_confidence": 0.9,
		"vehicle_year_from":        2012,
		"vehicle_year_to":          2026,
		"vehicle_year_confidence":  0.1,
		// Тип кузова — от IR-детектора номеров, не от движка атрибутики:
		// уверенность — оценка рамки машины в том же проходе.
		"vehicle_kind":             "van",
		"vehicle_kind_confidence":  0.93,
	}

	cases := []struct {
		name    string
		policy  VehicleAttributePolicy
		keep    []string
		dropped []string
	}{
		{
			name:    "политики нет — сохраняем всё как пришло",
			policy:  nil,
			keep:    []string{"plate_text", "color", "vehicle_make", "vehicle_year_from", "vehicle_kind"},
			dropped: nil,
		},
		{
			name:    "приём выключен — атрибуты машины выбрасываются целиком",
			policy:  stubVehiclePolicy{enabled: false},
			keep:    []string{"plate_text", "color"},
			dropped: []string{"vehicle_make", "vehicle_color", "vehicle_year_from", "vehicle_year_confidence", "vehicle_kind", "vehicle_kind_confidence"},
		},
		{
			name:    "порог отсекает слабую группу, сильную оставляет",
			policy:  stubVehiclePolicy{enabled: true, minConfidence: 0.5},
			keep:    []string{"plate_text", "vehicle_make", "vehicle_model", "vehicle_color", "vehicle_kind"},
			dropped: []string{"vehicle_year_from", "vehicle_year_to", "vehicle_year_confidence"},
		},
		{
			name:    "тип кузова ниже порога уходит вместе со своей уверенностью",
			policy:  stubVehiclePolicy{enabled: true, minConfidence: 0.95},
			keep:    []string{"plate_text"},
			dropped: []string{"vehicle_make", "vehicle_kind", "vehicle_kind_confidence", "vehicle_color_confidence"},
		},
	}

	sub := &DetectionSubscriber{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sub.vehiclePolicy = c.policy
			got := sub.filterVehicleAttributes(context.Background(), meta)

			for _, key := range c.keep {
				if _, ok := got[key]; !ok {
					t.Fatalf("ключ %q пропал, а должен остаться: %v", key, got)
				}
			}
			for _, key := range c.dropped {
				if _, ok := got[key]; ok {
					t.Fatalf("ключ %q остался, а должен быть отброшен: %v", key, got)
				}
			}
		})
	}
}

// TestFilterVehicleAttributesKeepsOtherKeys проверяет, что фильтр не задевает
// признаки, не относящиеся к машине.
func TestFilterVehicleAttributesKeepsOtherKeys(t *testing.T) {
	sub := &DetectionSubscriber{vehiclePolicy: stubVehiclePolicy{enabled: false}}
	got := sub.filterVehicleAttributes(context.Background(), map[string]any{
		"plate_text":   "А123ВС77",
		"confidence":   0.91,
		"color":        "blue",
		"color_top":    "black",
		"vehicle_make": "Kia",
		"vehicle_kind": "sedan",
	})
	if got["plate_text"] != "А123ВС77" || got["color"] != "blue" || got["color_top"] != "black" {
		t.Fatalf("посторонние признаки потеряны: %v", got)
	}
	if _, ok := got["confidence"]; !ok {
		t.Fatalf("confidence потерян: %v", got)
	}
	for _, key := range []string{"vehicle_make", "vehicle_kind"} {
		if _, ok := got[key]; ok {
			t.Fatalf("%s должен быть отброшен: %v", key, got)
		}
	}
}
