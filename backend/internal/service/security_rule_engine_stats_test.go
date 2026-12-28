package service

import "testing"

// Подробность последнего срабатывания на странице сценариев: номер важнее
// общей подробности события. Оператору нужно понять, на какую машину
// сработало правило, а «номер: A123BC77» в строке и без камеры не читается —
// поэтому камера идёт первой.
func TestRuleTriggerDetail(t *testing.T) {
	plate := ruleTriggerDetail(ruleEvent{
		CameraName:    "Ворота",
		ObjectClass:   "plate",
		PlateText:     "A123BC77",
		TriggerDetail: "номер: A123BC77",
	})
	if plate != "Ворота · A123BC77" {
		t.Errorf("ожидалось «Ворота · A123BC77», получено %q", plate)
	}

	// СКУД: номера нет, есть имя владельца карты — показываем его.
	acs := ruleTriggerDetail(ruleEvent{
		CameraName:    "Калитка",
		MatchedName:   "Катя",
		TriggerDetail: "проход по карте",
	})
	if acs != "Калитка · Катя" {
		t.Errorf("ожидалось «Калитка · Катя», получено %q", acs)
	}

	// Событие без камеры и без опознанного объекта не должно давать
	// строку-разделитель « · ».
	empty := ruleTriggerDetail(ruleEvent{ObjectClass: "person"})
	if empty != "person" {
		t.Errorf("ожидалось «person», получено %q", empty)
	}
}
