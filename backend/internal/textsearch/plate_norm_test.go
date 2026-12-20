package textsearch

import "testing"

// Нормализация нужна условиям по номеру в правилах охраны: OCR пишет
// латиницей, человек вводит кириллицей, а «*» в шаблоне означает любое
// число символов. В отличие от PlateLatin приводим всегда, даже если
// кириллицы в строке нет.
func TestPlateNorm(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"а123вс77", "A123BC77"},
		{"А123ВС 77", "A123BC77"},
		{"A123BC77", "A123BC77"},
		{"А123*", "A123*"},
		{"*147", "*147"},
		{"а 123 вс-77", "A123BC77"},
		{"", ""},
		{"   ", ""},
	}
	for _, c := range cases {
		if got := PlateNorm(c.in); got != c.want {
			t.Errorf("PlateNorm(%q) = %q, ожидалось %q", c.in, got, c.want)
		}
	}
}

// Условие по номеру должно срабатывать и по точному номеру, и по шаблону
// со «*», независимо от того, в каком алфавите набрано правило.
func TestPlateMatch(t *testing.T) {
	cases := []struct {
		plate, pattern string
		want           bool
	}{
		{"E267YM147", "Е267УМ147", true}, // кириллица в шаблоне
		{"E267YM147", "E267YM147", true},
		{"E267YM147", "E267YM14", false}, // без «*» — только целиком
		{"E267YM147", "E267*", true},
		{"E267YM147", "*147", true},
		{"E267YM147", "*267*", true},
		{"E267YM147", "A*", false},
		{"", "E267*", false}, // номера нет — условие не выполнено
		{"E267YM147", "", false},
		{"E267YM147", "*", true},
	}
	for _, c := range cases {
		if got := PlateMatch(c.plate, c.pattern); got != c.want {
			t.Errorf("PlateMatch(%q, %q) = %v, ожидалось %v", c.plate, c.pattern, got, c.want)
		}
	}
}

// Вырожденные шаблоны из одних «*» не должны вешать разбор: жадный
// алгоритм обязан закончиться за линейное время.
func TestPlateMatchManyStars(t *testing.T) {
	if !PlateMatch("A123BC77", "*A*1*2*3*B*C*7*7*") {
		t.Error("шаблон с множеством «*» должен совпадать")
	}
	if PlateMatch("A123BC77", "*A*1*2*3*B*C*7*7*8") {
		t.Error("лишний символ в конце шаблона не должен совпадать")
	}
}
