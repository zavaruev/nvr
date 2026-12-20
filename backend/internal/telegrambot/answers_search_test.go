package telegrambot

import (
	"testing"
	"time"
)

// searchPhrase решает, искать ли по архиву. Ошибка здесь означает либо
// «нашёл в архиве» на вопрос про погоду, либо «в сводке нет» на просьбу
// найти машину — то есть ровно ту жалобу, из-за которой правило появилось.
func TestSearchPhrase(t *testing.T) {
	cases := []struct {
		question string
		want     string
		explicit bool
		ok       bool
	}{
		{"найди шкода октавия", "шкода октавия", true, true},
		{"Найди, пожалуйста, чёрную шкоду", "чёрную шкоду", true, true},
		// Слово «номер» — указатель на госномер, в данных его нет.
		{"покажи номер 132", "132", true, true},
		{"на камере забор найти номер 136", "забор 136", false, true},
		{"была ли катя во дворе", "катя дворе", true, true},
		{"есть ли машина в архиве", "машина", true, true},
		// Вопрос без глагола поиска — раньше уходил в сводку и получал
		// «в сводке таких данных нет», хотя события в архиве были.
		{"кто приходил вечером", "человек", false, true},
		{"человек с собакой", "человек собакой", false, true},
		// Время без предмета: поиск событий окна, фраза пустая.
		{"что было вчера ночью", "", false, true},
		// Не поиск: вопросы про состояние системы остаются сводке.
		{"как дела", "", false, false},
		{"что происходит", "", false, false},
		{"сколько машин за сутки", "", false, false},
		// Глагол без объекта — тоже не поиск.
		{"найди", "", false, false},
		{"покажи", "", false, false},
	}

	for _, c := range cases {
		got, explicit, ok := searchPhrase(c.question)
		if ok != c.ok || got != c.want || (ok && explicit != c.explicit) {
			t.Errorf("%q: получено (%q, explicit=%v, %v), ожидалось (%q, explicit=%v, %v)",
				c.question, got, explicit, ok, c.want, c.explicit, c.ok)
		}
	}
}

// Окно времени из вопроса: без него «что было вчера ночью» вернуло бы
// самые свежие события недели вместо вчерашних.
func TestSearchTimeWindow(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 18, 9, 30, 0, 0, loc) // утро

	since, until, ok := searchTimeWindow("что было вчера ночью", now)
	if !ok {
		t.Fatal("вчера ночью: окно не распознано")
	}
	if since.Hour() != 0 || until.Hour() != 6 || since.Day() != 17 {
		t.Errorf("вчера ночью: получено %v–%v", since, until)
	}

	// «вечером» утром — это вчерашний вечер.
	since, until, ok = searchTimeWindow("кто был вечером", now)
	if !ok || since.Day() != 17 || since.Hour() != 18 || until.Hour() != 23 {
		t.Errorf("вечером утром: получено %v–%v (ok=%v)", since, until, ok)
	}

	if _, _, ok := searchTimeWindow("что было", now); ok {
		t.Error("без времени окно не должно задаваться")
	}
}

func TestStripCameraName(t *testing.T) {
	if got := stripCameraName("забор 136", "забор"); got != "136" {
		t.Errorf("имя камеры должно убираться: %q", got)
	}
	if got := stripCameraName("курятника человек", "Курятник-1"); got != "человек" {
		t.Errorf("основа слова должна убираться: %q", got)
	}
	if got := stripCameraName("красная машина", "кухня"); got != "красная машина" {
		t.Errorf("чужие слова трогать нельзя: %q", got)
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
