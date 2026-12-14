package telegrambot

import "testing"

// searchPhrase решает, искать ли по архиву. Ошибка здесь означает либо
// «нашёл в архиве» на вопрос про погоду, либо «в сводке нет» на просьбу
// найти машину — то есть ровно ту жалобу, из-за которой правило появилось.
func TestSearchPhrase(t *testing.T) {
	cases := []struct {
		question string
		want     string
		ok       bool
	}{
		{"найди шкода октавия", "шкода октавия", true},
		{"Найди, пожалуйста, чёрную шкоду", "чёрную шкоду", true},
		{"покажи номер 132", "номер 132", true},
		{"была ли катя во дворе", "катя дворе", true},
		{"есть ли машина в архиве", "машина", true},
		// Не поиск: вопросы к сводке остаются сводке.
		{"как дела", "", false},
		{"что происходит", "", false},
		{"сколько машин за сутки", "", false},
		// Глагол без объекта — тоже не поиск.
		{"найди", "", false},
		{"покажи", "", false},
	}

	for _, c := range cases {
		got, ok := searchPhrase(c.question)
		if ok != c.ok || got != c.want {
			t.Errorf("%q: получено (%q, %v), ожидалось (%q, %v)",
				c.question, got, ok, c.want, c.ok)
		}
	}
}

func TestTrimSentence(t *testing.T) {
	if got := trimSentence("короткая подпись", 90); got != "короткая подпись" {
		t.Errorf("короткий текст не должен меняться: %q", got)
	}
	long := "Чёрный Skoda Octavia седан стоит на снегу возле забора и дома с правой стороны кадра"
	got := trimSentence(long, 30)
	if len([]rune(got)) > 31 {
		t.Errorf("обрезанный текст длиннее предела: %q", got)
	}
}
