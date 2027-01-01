package textsearch

import "testing"

func TestPhraseTokens(t *testing.T) {
	got := PhraseTokens("Привет, это Проверка! Ёлка 2.")
	want := []string{"привет", "это", "проверка", "елка", "2"}
	if len(got) != len(want) {
		t.Fatalf("токены: %v, ожидалось %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("токен %d: %q, ожидалось %q", i, got[i], want[i])
		}
	}
	if len(PhraseTokens("   ...  ")) != 0 {
		t.Error("знаки препинания не должны давать слов")
	}
}

func TestPhraseMatch(t *testing.T) {
	cases := []struct {
		text, pattern string
		want          bool
	}{
		// Слово целиком, регистр и знаки препинания не важны.
		{"Караул! Помогите!", "караул", true},
		{"ПОМОГИТЕ", "помогите", true},
		// Не подстрока: «караул» в «караульном» — другое слово.
		{"караульное помещение", "караул", false},
		// Фраза — слова подряд.
		{"Открой калитку, пожалуйста", "открой калитку", true},
		{"открой скорее калитку", "открой калитку", false},
		// «ё» равна «е».
		{"елка горит", "ёлка", true},
		// «*» — любая часть слова.
		{"Помогите мне", "помог*", true},
		{"Откройте калитку", "*калит*", true},
		{"закрой калитку", "откр*", false},
		// Пустое не совпадает ни с чем.
		{"", "караул", false},
		{"караул", "", false},
		{"караул", "   ", false},
		// Многословный текст, совпадение в середине.
		{"мужик сказал караул и убежал", "караул", true},
	}
	for _, c := range cases {
		if got := PhraseMatch(c.text, c.pattern); got != c.want {
			t.Errorf("PhraseMatch(%q, %q) = %v, ожидалось %v",
				c.text, c.pattern, got, c.want)
		}
	}
}
