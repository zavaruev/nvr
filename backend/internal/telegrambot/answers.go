package telegrambot

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// countAnswer отвечает на вопрос «сколько» по данным сводки, не обращаясь
// к модели.
//
// Почему не модель. Числа — то, где маленькая модель ошибается чаще всего:
// на живом вопросе «сколько машин проехало» qwen2.5:3b, имея в сводке
// строку «Транспорт: 418 событий (машины 340, ...)», отвечала «проехало
// 340 машин» — брала один класс, теряла грузовики и называла события
// машинами. Уговорить её промптом не вышло. Счёт — это арифметика, и
// делать её должен код: он не устаёт и не переформулирует.
//
// Возвращает false, если вопрос не про количество: тогда отвечает модель.
func (b *Bot) countAnswer(ctx context.Context, question string) (string, bool) {
	if !asksForCount(question) {
		return "", false
	}

	class, ok := askedClass(question)
	if !ok {
		// «Сколько событий» без класса — общий итог.
		if !strings.Contains(normalized(question), "событ") {
			return "", false
		}
		class = "total"
	}

	since, period := b.periodFor(question)

	summary, err := b.store.Summary(ctx, since)
	if err != nil {
		// Не мешаем модели: пусть отвечает по сводке, которую соберёт
		// сама, — ошибка базы всё равно будет видна в её ответе.
		return "", false
	}

	counts := map[string]int{}
	for _, c := range summary.ByClass {
		counts[c.Class] = c.Count
	}

	switch class {
	case "transport":
		total := counts["car"] + counts["truck"] + counts["bus"] + counts["motorcycle"]
		if total == 0 {
			return period + " транспорта не было.", true
		}
		var parts []string
		for _, item := range []struct{ class, name string }{
			{"car", "машины"},
			{"truck", "грузовики"},
			{"bus", "автобусы"},
			{"motorcycle", "мотоциклы"},
		} {
			if n := counts[item.class]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", item.name, n))
			}
		}
		return fmt.Sprintf(
			"%s — %d %s транспорта: %s. Это события, а не уникальные машины: одна машина за поездку даёт несколько.",
			period, total, plural(total, "событие", "события", "событий"),
			strings.Join(parts, ", ")), true

	case "car":
		n := counts["car"]
		if n == 0 {
			return period + " машин не было.", true
		}
		answer := fmt.Sprintf("%s — %d %s с машинами",
			period, n, plural(n, "событие", "события", "событий"))
		var extra []string
		for _, item := range []struct{ class, name string }{
			{"truck", "грузовики"},
			{"bus", "автобусы"},
			{"motorcycle", "мотоциклы"},
		} {
			if v := counts[item.class]; v > 0 {
				extra = append(extra, fmt.Sprintf("%s — %d", item.name, v))
			}
		}
		if len(extra) > 0 {
			answer += " (отдельно: " + strings.Join(extra, ", ") + ")"
		}
		return answer + ". Это события, а не уникальные машины: одна машина за поездку даёт несколько.", true

	case "total":
		if summary.Total == 0 {
			return period + " событий не было.", true
		}
		var parts []string
		for _, c := range summary.ByClass {
			parts = append(parts, fmt.Sprintf("%s %d", classLabel(c.Class), c.Count))
		}
		return fmt.Sprintf("%s — %d %s: %s.",
			period, summary.Total, plural(summary.Total, "событие", "события", "событий"),
			strings.Join(parts, ", ")), true

	default:
		name, ok := className(class)
		if !ok {
			return "", false
		}
		n := counts[class]
		if n == 0 {
			return fmt.Sprintf("%s %s не было.", period, name), true
		}
		return fmt.Sprintf("%s: %s — %d %s.",
			period, name, n, plural(n, "событие", "события", "событий")), true
	}
}

// periodFor выбирает период по формулировке вопроса.
//
// «Сегодня» — это с начала суток, а не последние 24 часа: человек,
// спросивший «сколько машин сегодня», ждёт цифру за сегодняшний день, и
// прошлый вечер в неё попадать не должен. Всё остальное — скользящее окно
// сводки.
func (b *Bot) periodFor(question string) (time.Time, string) {
	now := time.Now()
	q := normalized(question)

	if hasAny(q, "сегодня", "с утра", "за день", "сегодняшн") {
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location()), "Сегодня"
	}
	return now.Add(-b.cfg.SummaryPeriod), sentencePeriod("за " + periodLabel(b.cfg.SummaryPeriod))
}

// asksForCount определяет, спрашивают ли количество.
func asksForCount(question string) bool {
	q := normalized(question)
	for _, marker := range []string{"сколько", "скока", "количество", "число", "посчитай"} {
		if strings.Contains(q, marker) {
			return true
		}
	}
	return false
}

// askedClass выясняет, о ком или о чём спрашивают.
//
// «Машины» в бытовом смысле — это весь транспорт, поэтому они выделены в
// отдельный случай: человеку нужно одно число, а классы в базе раздельные.
func askedClass(question string) (string, bool) {
	q := normalized(question)

	switch {
	case hasAny(q, "грузов", "фур", "фура"):
		return "truck", true
	case hasAny(q, "автобус"):
		return "bus", true
	case hasAny(q, "мотоцикл", "мото"):
		return "motorcycle", true
	case hasAny(q, "велосипед"):
		return "bicycle", true
	case hasAny(q, "машин", "автомобил", "легков", "транспорт", "проехал", "проехало", "проехали"):
		return "transport", true
	case hasAny(q, "человек", "люд", "прохож", "пешеход", "народу"):
		return "person", true
	case hasAny(q, "кош", "котов", "кота"):
		return "cat", true
	case hasAny(q, "собак", "псов"):
		return "dog", true
	case hasAny(q, "птиц", "птич"):
		return "bird", true
	}
	return "", false
}

// className называет класс во множественном числе для ответа.
func className(class string) (string, bool) {
	switch class {
	case "person":
		return "люди", true
	case "cat":
		return "кошки", true
	case "dog":
		return "собаки", true
	case "bird":
		return "птицы", true
	case "bicycle":
		return "велосипеды", true
	case "truck":
		return "грузовики", true
	case "bus":
		return "автобусы", true
	case "motorcycle":
		return "мотоциклы", true
	}
	return "", false
}

// plural выбирает форму слова по числу: 1 событие, 2 события, 5 событий.
func plural(n int, one, few, many string) string {
	if n%100 >= 11 && n%100 <= 14 {
		return many
	}
	switch n % 10 {
	case 1:
		return one
	case 2, 3, 4:
		return few
	}
	return many
}

// hasAny проверяет, есть ли в тексте хотя бы один из корней.
func hasAny(text string, roots ...string) bool {
	for _, root := range roots {
		if strings.Contains(text, root) {
			return true
		}
	}
	return false
}

// hasWordRoot ищет основы слов с начала слова, а не подстрокой.
//
// Нужна там, где короткая основа легко прячется в чужом слове: «ролик» в
// «кролике», «кадр» в «кадрах» (уже слово), «запис» в «записках». Текст
// должен быть уже приведён к нижнему регистру и без знаков препинания
// (normalized).
func hasWordRoot(text string, roots ...string) bool {
	for _, root := range roots {
		for i := 0; i+len(root) <= len(text); i++ {
			if text[i:i+len(root)] != root {
				continue
			}
			if i == 0 || text[i-1] == ' ' {
				return true
			}
		}
	}
	return false
}

// normalized приводит вопрос к нижнему регистру без знаков препинания:
// «Сколько машин, сегодня?» и «сколько машин сегодня» — один вопрос.
func normalized(text string) string {
	text = strings.ToLower(text)
	var sb strings.Builder
	for _, r := range text {
		switch {
		case r == 'ё':
			sb.WriteRune('е')
		case r >= 'а' && r <= 'я', r >= 'a' && r <= 'z',
			r >= '0' && r <= '9', r == ' ':
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// sentencePeriod делает фразу с заглавной буквы: «За сутки».
//
// Через руны, а не через первую «букву» строки: кириллица в UTF-8 занимает
// два байта, и phrase[:1] разрезал символ пополам — в ответе появлялся
// мусорный байт вместо «З».
func sentencePeriod(phrase string) string {
	if phrase == "" {
		return ""
	}
	runes := []rune(phrase)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}
