package handlers

import (
	"strings"
	"testing"
)

// Запрос-номер разбирается на нормализованный номер и его тело.
//
// Тело нужно из-за OCR: цифры региона он путает чаще всего, и один и тот
// же автомобиль читается как K136TK147, K136TK74, K136TK16.
func TestPlateQueryParts(t *testing.T) {
	cases := []struct {
		query string
		norm  string
		core  string
	}{
		{"К136ТК147", "K136TK147", "K136TK"},
		{"к136тк147", "K136TK147", "K136TK"},
		{"к136тк 147", "K136TK147", "K136TK"},
		{"K136TK147", "K136TK147", "K136TK"},
		{"М382АВ34", "M382AB34", "M382AB"},
		{"M382 AB34", "M382AB34", "M382AB"},
		{"K136TK", "K136TK", "K136TK"}, // без региона — тело равно номеру
		{"K136TK147?", "", ""},         // знак — не номер
		{"машина К136ТК147", "", ""},   // в номере нет лишних букв
		{"красная машина", "", ""},     // буквы без цифр
		{"147", "", ""},                // цифры без букв
		{"A12345", "", ""},             // одна буква — номером не считаем
		{"", "", ""},                   // пустой запрос
	}
	for _, c := range cases {
		norm, core := plateQueryParts(c.query)
		if norm != c.norm || core != c.core {
			t.Errorf("%q: получено (%q, %q), ожидалось (%q, %q)",
				c.query, norm, core, c.norm, c.core)
		}
	}
}

// Ступень совпадения номера: точный, по телу, похожий или никакой.
func TestPlateMatchKind(t *testing.T) {
	const want, core = "K136TK147", "K136TK"
	cases := []struct {
		plate string
		sim   float64
		want  string
	}{
		{"K136TK147", 1.0, plateMatchExact},
		{"К136ТК147", 1.0, plateMatchExact}, // в журнале латиница, в событии — как легло
		{"K136TK74", 0.462, plateMatchCore},
		{"K136TK16", 0.583, plateMatchCore},
		{"K136TA147", 0.538, plateMatchFuzzy}, // перепутана буква — уже не тело
		{"M382AB34", 0.0, ""},
		{"", 0.0, ""},
	}
	for _, c := range cases {
		if got := plateMatchKind(c.plate, want, core, c.sim); got != c.want {
			t.Errorf("%q (похожесть %.3f): получено %q, ожидалось %q",
				c.plate, c.sim, got, c.want)
		}
	}
	// Номер не спрашивали — ступени нет, даже если в событии номер есть.
	if got := plateMatchKind("K136TK147", "", "", 1.0); got != "" {
		t.Errorf("без номера в запросе получено %q", got)
	}
}

// Точное совпадение номера идёт в выдаче выше совпадения по телу, а то —
// выше похожего: одна перепутанная буква делает номер чужим.
func TestPlateMatchRankOrder(t *testing.T) {
	if plateMatchRank(plateMatchExact) <= plateMatchRank(plateMatchCore) {
		t.Error("точный номер не выше совпадения по телу")
	}
	if plateMatchRank(plateMatchCore) <= plateMatchRank(plateMatchFuzzy) {
		t.Error("совпадение по телу не выше похожего номера")
	}
	if plateMatchRank(plateMatchFuzzy) <= plateMatchRank("") {
		t.Error("похожий номер не выше совпадения не по номеру")
	}
}

// Условие поиска по номеру: тело номера ищется всегда, похожесть — только
// когда есть pg_trgm (его спрашивает обработчик, у разбора запроса базы нет).
func TestWherePlateConditions(t *testing.T) {
	parsed := parseArchiveSearch("К136ТК147")
	condition, args := parsed.where("e.", 3)

	if !strings.Contains(condition, "LIKE $") {
		t.Fatalf("в условии нет поиска по телу номера: %s", condition)
	}
	foundCoreArg := false
	for _, arg := range args {
		if arg == "K136TK%" {
			foundCoreArg = true
		}
	}
	if !foundCoreArg {
		t.Errorf("тело номера не попало в аргументы: %v", args)
	}
	if strings.Contains(condition, "similarity(") {
		t.Errorf("похожесть включилась без разрешения обработчика: %s", condition)
	}

	// С разрешением обработчика добавляется и похожесть.
	parsed.fuzzy = true
	fuzzyCondition, fuzzyArgs := parsed.where("e.", 3)
	if !strings.Contains(fuzzyCondition, "similarity(") {
		t.Fatalf("нет условия похожести номера: %s", fuzzyCondition)
	}
	foundNormArg := false
	for _, arg := range fuzzyArgs {
		if arg == "K136TK147" {
			foundNormArg = true
		}
	}
	if !foundNormArg {
		t.Errorf("нормализованный номер не попал в аргументы: %v", fuzzyArgs)
	}
}

// Текст, который номером не является, условий по номеру не добавляет:
// иначе «красная машина» начала бы сравниваться с номерами по похожести.
func TestWhereNoPlateConditionsForText(t *testing.T) {
	parsed := parseArchiveSearch("красная машина")
	parsed.fuzzy = true
	condition, args := parsed.where("e.", 3)

	if strings.Contains(condition, "similarity(") {
		t.Errorf("похожесть номера включилась для текстового запроса: %s", condition)
	}
	if parsed.PlateCore != "" || parsed.PlateNorm != "" {
		t.Errorf("текстовый запрос разобран как номер: %q / %q", parsed.PlateNorm, parsed.PlateCore)
	}
	// Аргументы-шаблоны здесь — слова имени и атрибутов («%красная%»), а не
	// начало номера: шаблон тела номера — это буквы с цифрами.
	for _, arg := range args {
		if s, ok := arg.(string); ok && strings.HasSuffix(s, "%") {
			if looksLikePlatePrefix(strings.TrimSuffix(s, "%")) {
				t.Errorf("в условия попал шаблон тела номера: %q", s)
			}
		}
	}
}

// looksLikePlatePrefix — шаблон похож на начало номера: буквы с цифрами
// в верхнем регистре.
func looksLikePlatePrefix(s string) bool {
	if s == "" {
		return false
	}
	var letters, digits int
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			letters++
		case r >= '0' && r <= '9':
			digits++
		default:
			return false
		}
	}
	return letters > 0 && digits > 0
}
