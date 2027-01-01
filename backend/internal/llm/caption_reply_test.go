package llm

import (
	"strings"
	"testing"
)

// Ответ модели — JSON с описанием и номерами: разбираем оба поля.
// Номер приводится к тому же виду, в каком его хранит журнал: латиница,
// верхний регистр, без разделителей.
func TestParseCaptionReplyJSON(t *testing.T) {
	reply := `{"description": "Белый Kia Rio движется вперёд со скоростью 73 км/ч.", "plates": ["А123ВС 77"]}`

	res := parseCaptionReply(reply)
	if res.Description != "Белый Kia Rio движется вперёд со скоростью 73 км/ч." {
		t.Errorf("описание: %q", res.Description)
	}
	if len(res.Plates) != 1 || res.Plates[0] != "A123BC77" {
		t.Errorf("номера: %v", res.Plates)
	}
}

// Модель отвечает не только JSON: обёртка в markdown — обычное дело.
func TestParseCaptionReplyWithMarkdownFence(t *testing.T) {
	reply := "```json\n{\"description\": \"Два человека у калитки.\", \"plates\": []}\n```"

	res := parseCaptionReply(reply)
	if res.Description != "Два человека у калитки." {
		t.Errorf("описание: %q", res.Description)
	}
	if len(res.Plates) != 0 {
		t.Errorf("номера: %v", res.Plates)
	}
}

// Обрыв по max_tokens: JSON не закрыт, но текст описания уже есть. Терять
// описание из-за сломанного формата нельзя.
func TestParseCaptionReplyTruncated(t *testing.T) {
	reply := `{"description": "Белый автомобиль едет по улице", "plates": ["А123`

	res := parseCaptionReply(reply)
	if res.Description != "Белый автомобиль едет по улице" {
		t.Errorf("описание: %q", res.Description)
	}
	// Номера из обрезанного массива не берём: строка может быть куском
	// настоящего номера.
	if len(res.Plates) != 0 {
		t.Errorf("номера из обрезанного ответа: %v", res.Plates)
	}
}

// Модель ответила прозой (другая версия, другой сервер) — считаем весь
// текст описанием, как было до перехода на JSON.
func TestParseCaptionReplyPlainText(t *testing.T) {
	res := parseCaptionReply("Белый автомобиль проезжает вперёд со скоростью 73 км/ч.")
	if res.Description != "Белый автомобиль проезжает вперёд со скоростью 73 км/ч." {
		t.Errorf("описание: %q", res.Description)
	}
	if len(res.Plates) != 0 {
		t.Errorf("номера: %v", res.Plates)
	}
}

// Мусор в поле plates отсеивается: на просьбу «верни []» qwen2.5vl отдаёт
// ["[]"], время с впечатанной в кадр карточки считает номером, а на кадре
// машины без номера выдаёт «A12345» — правдоподобную выдумку.
func TestParseCaptionReplyFiltersJunkPlates(t *testing.T) {
	reply := `{"description": "Белый автомобиль.", "plates": ` +
		`["[]", "01.01.2027 15:40:41", "123456", "A12345", "", ` +
		`"А123ВС 77", "а123вс 77", "М382АВ34"]}`

	res := parseCaptionReply(reply)
	if len(res.Plates) != 2 {
		t.Fatalf("ожидались два разных номера, получено %v", res.Plates)
	}
	// Повтор в другом регистре и с пробелами — тот же номер.
	if res.Plates[0] != "A123BC77" || res.Plates[1] != "M382AB34" {
		t.Errorf("номера: %v", res.Plates)
	}
}

// Пустое описание — это «описывать нечего», а не ошибка разбора.
func TestParseCaptionReplyEmptyDescription(t *testing.T) {
	res := parseCaptionReply(`{"description": "", "plates": []}`)
	if res.Description != "" {
		t.Errorf("описание: %q", res.Description)
	}
	// null в description — ответ режима номеров, тоже не ошибка.
	res = parseCaptionReply(`{"description": null, "plates": ["А123ВС 77"]}`)
	if res.Description != "" {
		t.Errorf("описание из null: %q", res.Description)
	}
	if len(res.Plates) != 1 {
		t.Errorf("номера: %v", res.Plates)
	}
}

// «На кадре» — шум в журнале: подпись висит под снимком, и так видно, что
// это кадр. Просьбу в задании модель игнорирует, поэтому снимаем сами.
func TestCleanCaptionStripsFrameWords(t *testing.T) {
	cases := map[string]string{
		"На кадре видна улица.":        "Видна улица.",
		"на снимке: два человека":      "Два человека",
		"На изображении — пустой двор": "Пустой двор",
		"На кадре": "На кадре",
		"Белый автомобиль у забора.": "Белый автомобиль у забора.",
	}
	for in, want := range cases {
		if got := cleanCaption(in); got != want {
			t.Errorf("из %q получено %q, ожидалось %q", in, got, want)
		}
	}
}

// Кавычки и слова «пусто» убираются так же, как до перехода на JSON.
func TestCleanCaptionTrimsQuotesAndEmpty(t *testing.T) {
	if got := cleanCaption(" «Белый автомобиль» "); got != "Белый автомобиль" {
		t.Errorf("кавычки не убраны: %q", got)
	}
	for _, in := range []string{"", "пусто", "пусто.", "empty"} {
		if got := cleanCaption(in); got != "" {
			t.Errorf("из %q получено %q, ожидалась пустая подпись", in, got)
		}
	}
}

// Режим номеров не просит описание: модель не должна тратить на него время.
func TestCaptionPromptPlatesMode(t *testing.T) {
	prompt := captionPromptFor(CaptionModePlates, nil)
	if strings.Contains(prompt, "Напиши по-русски") {
		t.Errorf("в режиме номеров осталась просьба описать кадр:\n%s", prompt)
	}
	if !strings.Contains(prompt, `"description": null`) {
		t.Errorf("в режиме номеров нет пустого описания в формате ответа:\n%s", prompt)
	}
	if strings.Contains(prompt, subjectMark) {
		t.Errorf("в задании осталась подстановка %q:\n%s", subjectMark, prompt)
	}
}

// Номер принимается только правдоподобный и приводится к виду журнала.
//
// Каждый отказ здесь — это чужое событие в выдаче поиска по архиву, поэтому
// проверка строгая: букв и цифр минимум по две, только латиница/кириллица,
// без знаков препинания.
func TestSanitizePlatesFormat(t *testing.T) {
	cases := []struct {
		in   string
		want string // пусто — номер отброшен
	}{
		{"А123ВС 77", "A123BC77"},
		{"а123вс77", "A123BC77"},
		{"M382AB34", "M382AB34"},
		{"AB123CD", "AB123CD"},
		{"а 123 вс 77", "A123BC77"},
		{"A12345", ""},
		{"123456", ""},
		{"01.01.2027 15:40:41", ""},
		{"[]", ""},
		{"京A12345", ""},
		{"А12", ""},
	}
	for _, c := range cases {
		got := sanitizePlates([]string{c.in})
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("%q: ожидался отказ, получено %v", c.in, got)
			}
			continue
		}
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%q: получено %v, ожидалось %q", c.in, got, c.want)
		}
	}
}
