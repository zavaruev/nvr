package telegrambot

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/google/uuid"
)

// searchLookback — за какой период ищем по просьбе «найди …».
//
// Неделя, а не сутки: вопрос «найди шкода октавия» задают про событие,
// которое уже видели, и оно часто было вчера или позавчера. Больше недели
// не берём, чтобы ответ оставался быстрым и не превращался в выгрузку.
const searchLookback = 7 * 24 * time.Hour

// searchStopWords — слова, которые не помогают найти событие.
//
// Время и служебные слова человек говорит естественно: «найди чёрную шкоду
// вчера». В запросе они лишние: поиск требует, чтобы совпало КАЖДОЕ слово,
// и «вчера» гасило бы находку, хотя машина в архиве есть. Период и так
// задан окном поиска.
var searchStopWords = map[string]bool{
	"вчера": true, "сегодня": true, "утром": true, "днем": true, "днём": true,
	"вечером": true, "ночью": true, "дня": true, "дней": true, "сутки": true,
	"недавно": true, "раньше": true, "сейчас": true, "потом": true,
	"на": true, "в": true, "во": true, "за": true, "и": true, "с": true,
	"по": true, "мне": true, "нам": true, "там": true, "тут": true,
	"это": true, "этот": true, "эта": true, "эти": true, "тот": true,
}

// searchFillers — вежливые вставки, которые не относятся к запросу.
var searchFillers = []string{"пожалуйста", "плиз", "будь добр", "будьте добры"}

// searchVerbs — с чего начинается просьба найти событие в архиве.
//
// Разбор нарочно простой и без модели: помощник должен отвечать и тогда,
// когда модель недоступна — а именно в этот момент сводка отвечала
// «в сводке таких данных нет» на вопрос про событие, которое есть.
var searchVerbs = []string{
	"найди", "найдите", "найти", "поищи", "поищите", "ищи", "ищите",
	"покажи", "покажите", "показать", "выведи", "выведите",
	"есть ли", "был ли", "была ли", "были ли", "было ли",
}

// searchPhrase выделяет из вопроса то, что нужно искать.
//
// Возвращает false, если вопрос не про поиск по архиву: тогда работает
// обычный ответ по сводке. Это важно — иначе на «что происходит» помощник
// начал бы искать слово «происходит» по подписям кадров.
func searchPhrase(question string) (string, bool) {
	text := strings.ToLower(strings.TrimSpace(question))
	matched := false
	for i := 0; i < 3; i++ {
		changed := false
		for _, verb := range searchVerbs {
			// После глагола бывает запятая: «найди, пожалуйста, …».
			if strings.HasPrefix(text, verb+" ") || strings.HasPrefix(text, verb+",") {
				text = strings.TrimSpace(strings.TrimPrefix(text[len(verb):], ","))
				changed = true
				matched = true
				break
			}
		}
		if !changed {
			break
		}
	}
	// Без глагола это не просьба искать: «как дела» и «что происходит» —
	// вопросы к сводке, и отправлять их в архив нельзя.
	if !matched {
		return "", false
	}
	// Вежливые вставки в начале: «найди, пожалуйста, …». Убираем их до
	// проверки на содержательность, иначе «пожалуйста» уедет в запрос.
	for {
		trimmed := false
		for _, filler := range searchFillers {
			rest := strings.TrimPrefix(text, filler)
			if rest != text {
				text = strings.TrimSpace(strings.TrimPrefix(rest, ","))
				trimmed = true
			}
		}
		if !trimmed {
			break
		}
	}

	// Хвостовая вежливость и знаки: «найди шкода октавия, пожалуйста».
	text = strings.Trim(text, " .,!?;:«»\"'")
	for _, tail := range []string{" пожалуйста", " плиз", " в архиве", " за неделю", " за сутки"} {
		text = strings.TrimSuffix(text, tail)
	}
	// Служебные и временные слова выбрасываем: они не помогают найти
	// событие, но обязаны совпасть при поиске.
	kept := make([]string, 0, 4)
	for _, word := range strings.Fields(text) {
		clean := strings.Trim(word, " .,!?;:«»\"'")
		if clean == "" || searchStopWords[clean] {
			continue
		}
		kept = append(kept, clean)
	}
	text = strings.Join(kept, " ")

	// Слишком короткая фраза — это не поиск: «найди» без объекта,
	// «найди его» и подобное. Оставляем такие вопросы сводке.
	meaningful := 0
	for _, word := range strings.Fields(text) {
		if len([]rune(word)) >= 3 {
			meaningful++
		}
	}
	if meaningful == 0 {
		return "", false
	}
	return text, true
}

// searchAnswer отвечает на просьбу найти событие по описанию.
//
// Вторым значением возвращается «ответил»: false означает «это не про
// поиск, спроси модель по сводке».
func (b *Bot) searchAnswer(ctx context.Context, question string) (string, bool) {
	return b.searchAnswerScoped(ctx, question, uuid.Nil)
}

// searchAnswerScoped — то же в пределах одной камеры.
//
// cameraID == uuid.Nil означает «по всей системе».
func (b *Bot) searchAnswerScoped(ctx context.Context, question string, cameraID uuid.UUID) (string, bool) {
	phrase, ok := searchPhrase(question)
	if !ok || b.store == nil {
		return "", false
	}

	since := time.Now().Add(-searchLookback)
	events, err := b.store.SearchEventsIn(ctx, phrase, since, 5, cameraID)
	if err != nil {
		// Ошибка поиска не повод молчать: пусть ответит сводка.
		log.Warn().Err(err).Str("query", phrase).Msg("помощник: поиск по архиву не удался")
		return "", false
	}

	if len(events) == 0 {
		// Честный ответ про архив, а не про сводку: человек ищет событие,
		// и «в сводке таких данных нет» звучит как «система ничего не
		// видела».
		return fmt.Sprintf(
			"В архиве за %s по запросу «%s» ничего не нашёл. Попробуйте назвать марку, цвет, номер или камеру — или откройте поиск по архиву.",
			periodLabel(searchLookback), phrase), true
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Нашёл в архиве за %s: %d.\n", periodLabel(searchLookback), len(events))
	for _, ev := range events {
		line := "• " + ev.Time.Format("02.01 15:04") + ", " + ev.Camera
		if ev.Matched != "" {
			line += ", " + ev.Matched
		}
		if caption := strings.TrimSpace(ev.Caption); caption != "" {
			line += ": " + trimSentence(caption, 90)
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	out.WriteString("\nПолный список — на странице «События»: там можно открыть кадр и запись.")
	return out.String(), true
}

// searchMedia возвращает видео (или снимок) найденного события.
//
// Зачем не только текст. Человек просит «найди шкода октавия» не ради
// списка строк: ему нужен кадр и запись, где это было. Список без файла
// заставляет искать событие руками в архиве, хотя система его уже нашла.
//
// Что показываем: запись, в которую попало время события. Если записи нет
// (камера без пребуфера или чистка успела), отдаём снимок события — он есть
// у каждого события с сохранённым кадром. Если нет и его, возвращаем
// handled=false: пусть ответит текстовый путь со списком.
func (b *Bot) searchMedia(ctx context.Context, question string) mediaResult {
	return b.searchMediaScoped(ctx, question, uuid.Nil)
}

// searchMediaScoped — файл найденного события в пределах одной камеры.
func (b *Bot) searchMediaScoped(ctx context.Context, question string, cameraID uuid.UUID) mediaResult {
	phrase, ok := searchPhrase(question)
	if !ok || b.store == nil || b.files == nil {
		return mediaResult{}
	}

	events, err := b.store.SearchEventsIn(ctx, phrase, time.Now().Add(-searchLookback), 5, cameraID)
	if err != nil || len(events) == 0 {
		return mediaResult{}
	}

	first := events[0]
	note := ""
	if len(events) > 1 {
		// Остальные совпадения перечислены в подписи одним числом: списком
		// из пяти строк подпись к видео не читается.
		note = fmt.Sprintf("Ещё %d похожих событий — в журнале «События».", len(events)-1)
	}

	clip, clipErr := b.store.ClipAt(ctx, first.CameraID, first.Time)
	if clipErr != nil {
		log.Warn().Err(clipErr).Msg("помощник: запись события не найдена")
	}
	if clip != nil {
		data, size, readErr := b.files.ReadStoredFile(ctx, clip.Path)
		if readErr != nil {
			log.Warn().Err(readErr).Str("path", clip.Path).
				Msg("помощник: не удалось прочитать запись события")
		}
		if readErr == nil && len(data) > 0 && size <= maxVideoBytes {
			return mediaResult{Handled: true, Payload: &mediaPayload{
				Kind:        "video",
				Data:        data,
				Caption:     b.searchCaption(first, note),
				RecordingID: clip.ID,
				EventID:     first.ID,
				CameraName:  first.Camera,
				When:        first.Time,
			}}
		}
	}

	// Видео не получилось — отдаём снимок события: он отвечает на вопрос
	// «что там было», а запись человек откроет кнопкой в архиве.
	if strings.TrimSpace(first.Snapshot) != "" {
		if data, _, readErr := b.files.ReadStoredFile(ctx, first.Snapshot); readErr == nil && len(data) > 0 {
			return mediaResult{Handled: true, Payload: &mediaPayload{
				Kind:       "photo",
				Data:       data,
				Caption:    b.searchCaption(first, note),
				EventID:    first.ID,
				CameraName: first.Camera,
				When:       first.Time,
			}}
		}
	}
	return mediaResult{}
}

// searchCaption собирает подпись к найденному событию.
func (b *Bot) searchCaption(ev Event, note string) string {
	parts := []string{fmt.Sprintf("<b>%s</b> · %s · %s",
		escapeKeepTags(ev.Camera),
		ev.Time.Format("02.01 15:04"),
		classLabel(ev.Class),
	)}
	if ev.Matched != "" {
		parts = append(parts, escapeKeepTags(ev.Matched))
	}
	if caption := strings.TrimSpace(ev.Caption); caption != "" {
		parts = append(parts, escapeKeepTags(trimSentence(caption, 120)))
	}
	if note != "" {
		parts = append(parts, escapeKeepTags(note))
	}
	// Ссылка на момент события: по ней запись открывается там, где она
	// есть, даже если видео не приложено (клип не снят или удалён чисткой).
	if b.archiveLink != nil {
		if link := b.archiveLink(ev.CameraID, ev.Time); link != "" {
			parts = append(parts, `<a href="`+html.EscapeString(link)+`">Открыть в архиве</a>`)
		}
	}
	return trimCaption(strings.Join(parts, "\n"))
}

// trimSentence обрезает подпись кадра по границе слова.
func trimSentence(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	cut := string(runes[:limit])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return cut + "…"
}
