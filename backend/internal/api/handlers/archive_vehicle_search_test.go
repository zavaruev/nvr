package handlers

import (
	"strings"
	"testing"
)

func TestWhereVehicleConditionIsMandatory(t *testing.T) {
	// Марка и модель — не «одна из трактовок», а требование: оператор,
	// пишущий «шкода октавия», хочет эту машину, а не всё, где слова
	// встретились по отдельности (живой случай: выдача — 60 любых машин).
	parsed := parseArchiveSearch("шкода октавия")
	parsed.Vehicle = []string{"skoda", "octavia"}
	condition, args := parsed.where("e.", 3)

	if strings.Count(condition, "(") != strings.Count(condition, ")") {
		t.Fatalf("несбалансированные скобки: %s", condition)
	}
	vehicleCond := "(COALESCE(e.metadata->>'vehicle_make','') ILIKE $"
	if strings.Count(condition, vehicleCond) < 2 {
		t.Errorf("условие по марке должно быть и в OR, и обязательным поверх него: %s", condition)
	}
	if !strings.Contains(condition, ") AND "+vehicleCond) {
		t.Errorf("условие по марке не стало обязательным: %s", condition)
	}
	// Каждое слово марки — свой аргумент (шкода И октавия), плюс остальные
	// фильтры запроса.
	patterns := 0
	for _, arg := range args {
		if text, ok := arg.(string); ok && strings.HasPrefix(text, "%") {
			patterns++
		}
	}
	if patterns < 2 {
		t.Errorf("не нашлось по шаблону на каждое слово марки: %v", args)
	}

	// Без марки обязательного условия нет — иначе запрос «красная машина»
	// требовал бы марки, которой в кадре никто не распознавал.
	plain, _ := parseArchiveSearch("красная машина").where("e.", 3)
	if strings.Contains(plain, "vehicle_make") {
		t.Errorf("в условии без марки появилась проверка марки: %s", plain)
	}
}

func TestColorCaptionConditionUsesColorWords(t *testing.T) {
	// Подпись подтверждает цвет машины по паре слов «цвет + класс», а не
	// совпадением всей фразы: «красная машина ваз 2110» должна находить
	// кадр «Красная машина на улице», хотя слов «ваз 2110» в подписи нет.
	// Пара нужна и ради обратного: подпись «женщина с красным пакетом
	// рядом с машиной» цвет машины не подтверждает — красный там про пакет.
	condition, _ := parseArchiveSearch("красная машина ваз 2110").where("e.", 3)
	if !strings.Contains(condition, "to_tsquery('russian', '(красн <-> машин)") {
		t.Errorf("подпись не подтверждает цвет парой «цвет + класс»: %s", condition)
	}
	if !strings.Contains(condition, "(машин <-> красн)") {
		t.Errorf("обратный порядок слов в подписи не проверяется: %s", condition)
	}
	// Запрос без класса в эту ветку не идёт: цвет там и так в общем OR.
	if only := colorCaptionCondition("e.", nil, nil); only != "" {
		t.Errorf("без цветов условие подписи должно быть пустым: %s", only)
	}
}

func TestExactFirst(t *testing.T) {
	// Точное совпадение по признакам — факт, косинус — догадка CLIP:
	// «тойота камри» показывала Camry второй, а первой — человека с 25%
	// сходства. Точные попадания должны стоять выше, порядок внутри
	// группы сохраняется.
	hits := []SemanticResult{
		{EventID: "vector-1", Score: 0.25},
		{EventID: "exact-1", Score: 0, Lexical: true},
		{EventID: "vector-2", Score: 0.24},
		{EventID: "exact-2", Score: 0.3, Lexical: true},
	}
	got := exactFirst(hits)
	want := []string{"exact-1", "exact-2", "vector-1", "vector-2"}
	for i, id := range want {
		if got[i].EventID != id {
			t.Fatalf("порядок: получено %v, ожидалось %v", eventIDs(got), want)
		}
	}
}

func TestVehicleTextMatches(t *testing.T) {
	if !vehicleTextMatches("Toyota Camry", []string{"toyota", "camry"}) {
		t.Error("марка и модель должны находиться в строке признаков")
	}
	if vehicleTextMatches("Toyota Camry", []string{"toyota", "corolla"}) {
		t.Error("каждое слово марки обязательно, а не любое из них")
	}
	if vehicleTextMatches(" ", []string{"lada"}) {
		t.Error("пустая строка признаков не совпадает ни с чем")
	}
}

func TestNormalizeVehicleWordsAlias(t *testing.T) {
	// В таблице пар mm2 нет ни «ВАЗ», ни «VAZ» — там «Lada»: без перевода
	// «ваз 2110» не совпало бы даже с теми Lada, что модель узнала.
	got := normalizeVehicleWords([]string{"ВАЗ", "2110", "vaz", "Lada"})
	want := []string{"lada", "2110"}
	if len(got) != len(want) {
		t.Fatalf("получено %v, ожидалось %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("получено %v, ожидалось %v", got, want)
		}
	}
}

// eventIDs — идентификаторы результатов строкой: так удобнее сравнивать
// порядок выдачи в сообщении об ошибке.
func eventIDs(hits []SemanticResult) []string {
	out := make([]string, 0, len(hits))
	for _, hit := range hits {
		out = append(out, hit.EventID)
	}
	return out
}
