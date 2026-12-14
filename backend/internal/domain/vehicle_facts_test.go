package domain

import (
	"strings"
	"testing"
)

// TestVehicleFacts — признаки машины для промпта зрячей модели.
//
// Проверяем три вещи, каждая из которых уже приводила к ошибке в черновике:
// перевод значений словаря модели на русский, порядок «от надёжного к
// спорному» и отсутствие пустых фраз, когда признака нет.
func TestVehicleFacts(t *testing.T) {
	t.Run("полный набор признаков", func(t *testing.T) {
		facts := VehicleFacts(map[string]any{
			"vehicle_make":        "Infiniti",
			"vehicle_model":       "JX35",
			"vehicle_body":        "SUV",
			"vehicle_color":       "white",
			"vehicle_orientation": "Rear",
			"vehicle_year_from":   float64(2013),
			"vehicle_year_to":     float64(2013),
		})
		want := []string{
			"признаки машины, определённые по номеру:",
			"марка и модель: Infiniti JX35",
			"цвет кузова: белый",
			"тип кузова: внедорожник",
			"видна сзади",
			"год выпуска: 2013",
		}
		if strings.Join(facts, "|") != strings.Join(want, "|") {
			t.Fatalf("признаки\n получили: %v\n ждали:   %v", facts, want)
		}
	})

	t.Run("нет атрибутов — пусто", func(t *testing.T) {
		// Пустой результат означает «промпт обычный»: иначе в задание
		// попал бы заголовок без единого факта, и модель начала бы его
		// пересказывать вместо описания кадра.
		if facts := VehicleFacts(map[string]any{"plate_text": "У214АА147"}); facts != nil {
			t.Fatalf("ждали nil, получили %v", facts)
		}
		if facts := VehicleFacts(nil); facts != nil {
			t.Fatalf("ждали nil, получили %v", facts)
		}
	})

	t.Run("только цвет", func(t *testing.T) {
		facts := VehicleFacts(map[string]any{"vehicle_color": "white"})
		if len(facts) != 2 || facts[1] != "цвет кузова: белый" {
			t.Fatalf("получили %v", facts)
		}
	})

	t.Run("незнакомое значение остаётся как есть", func(t *testing.T) {
		// Словарь модели шире нашего: потерять признак из-за отсутствия
		// перевода хуже, чем оставить его латиницей.
		facts := VehicleFacts(map[string]any{"vehicle_body": "Spacevan"})
		if len(facts) != 2 || facts[1] != "тип кузова: Spacevan" {
			t.Fatalf("получили %v", facts)
		}
	})

	t.Run("год диапазоном", func(t *testing.T) {
		facts := VehicleFacts(map[string]any{
			"vehicle_make":      "Toyota",
			"vehicle_year_from": float64(2012),
			"vehicle_year_to":   float64(2015),
		})
		if facts[len(facts)-1] != "год выпуска: 2012–2015" {
			t.Fatalf("получили %v", facts)
		}
	})

	t.Run("значение словаря в другом регистре", func(t *testing.T) {
		facts := VehicleFacts(map[string]any{"vehicle_color": "White"})
		if len(facts) != 2 || facts[1] != "цвет кузова: белый" {
			t.Fatalf("получили %v", facts)
		}
	})
}
