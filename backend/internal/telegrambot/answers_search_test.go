package telegrambot

import (
	"testing"
	"time"

	"github.com/google/uuid"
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

// «Найди кролик» — поиск по архиву, а не просьба прислать видео с камеры.
//
// Основа «ролик» пряталась внутри слова «кролик», и помощник уходил в
// «Не понял, с какой камеры» вместо поиска по сказанным словам.
func TestMediaIntentDoesNotEatSpeechWord(t *testing.T) {
	cameras := []Camera{{ID: uuid.New(), Name: "кухня", Enabled: true}}
	if intent, ok := parseMediaIntent("найди кролик", cameras); ok {
		t.Fatalf("вопрос про кролика принят за просьбу видео: %+v", intent)
	}
	// Настоящая просьба про ролик при этом работает.
	if _, ok := parseMediaIntent("пришли ролик с кухни", cameras); !ok {
		t.Fatal("просьба прислать ролик перестала разбираться")
	}
}

// hasWordRoot: основа с начала слова совпадает, внутри чужого слова — нет.
func TestHasWordRoot(t *testing.T) {
	cases := []struct {
		text string
		root string
		want bool
	}{
		{"пришли ролик", "ролик", true},
		{"найди кролик", "ролик", false},
		{"видео с кухни", "видео", true},
		{"записи за вчера", "запис", true},
		{"ролик", "ролик", true},
	}
	for _, c := range cases {
		if got := hasWordRoot(c.text, c.root); got != c.want {
			t.Errorf("hasWordRoot(%q, %q) = %v, ожидалось %v", c.text, c.root, got, c.want)
		}
	}
}

// Вопрос «кто говорил про кролика» должен превращаться в поиск по слову
// «кролика»: слова разговора и предлог в записи Whisper не встречаются, и с
// ними поиск по речи не находил ничего.
func TestSearchPhraseDropsTalkWords(t *testing.T) {
	phrase, _, ok := searchPhrase("кто говорил про кролика")
	if !ok {
		t.Fatal("вопрос про сказанное слово не распознан как поиск")
	}
	if phrase != "кролика" {
		t.Fatalf("фраза для поиска: %q, ожидалось %q", phrase, "кролика")
	}
}
