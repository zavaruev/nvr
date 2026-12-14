package textsearch

import "testing"

// Скелет слова — основа сравнения марок и моделей при разном написании.
// Ошибка здесь означает, что поиск «шкода октавия» снова перестанет
// находить Skoda Octavia, поэтому правила проверяются тестом.
func TestVehicleSkeleton(t *testing.T) {
	pairs := [][2]string{
		{"шкода", "skoda"},
		{"октавия", "octavia"},
		{"тойота", "toyota"},
		{"камри", "camry"},
		{"фольксваген", "volkswagen"},
		{"ниссан", "nissan"},
		{"хендай", "hyundai"},
		{"фургон", "van"}, // не совпадёт: правило не про перевод, а про звучание
	}
	for _, p := range pairs {
		got, want := VehicleSkeleton(p[0]), VehicleSkeleton(p[1])
		if p[0] == "фургон" {
			if got == want {
				t.Errorf("%s и %s не должны совпадать скелетами (%q)", p[0], p[1], got)
			}
			continue
		}
		if got != want {
			t.Errorf("%s → %q, %s → %q: скелеты должны совпадать", p[0], got, p[1], want)
		}
	}
}

func TestVehicleWordsMatch(t *testing.T) {
	cases := []struct {
		query, candidate string
		want             bool
	}{
		{"шкода", "Skoda", true},
		{"октавия", "Octavia", true},
		{"шкода", "Toyota", false},
		// Короткие слова не сравниваем: «ва» совпало бы с чем угодно.
		{"ва", "Van", false},
		// Точное вхождение — тоже совпадение: поиск любит фрагменты.
		{"октав", "Octavia", true},
		// Короткие названия марок словарь знает точно, по звучанию
		// они не сходятся: «рено» — «rn», «renault» — «rnlt».
		{"рено", "Renault", true},
	}
	for _, c := range cases {
		if got := VehicleWordsMatch(c.query, c.candidate); got != c.want {
			t.Errorf("%q vs %q: получено %v, ожидалось %v", c.query, c.candidate, got, c.want)
		}
	}
}

func TestVehicleTextMatches(t *testing.T) {
	caption := "Чёрный Skoda Octavia седан стоит на снегу."
	if !VehicleTextMatches("шкода", caption) {
		t.Error("«шкода» должна найтись в подписи с Skoda")
	}
	if !VehicleTextMatches("октавия", caption) {
		t.Error("«октавия» должна найтись в подписи с Octavia")
	}
	if VehicleTextMatches("лада", caption) {
		t.Error("«лада» не должна находиться в подписи про Skoda")
	}
	if VehicleTextMatches("шкода", "") {
		t.Error("пустая подпись не совпадает ни с чем")
	}
}
