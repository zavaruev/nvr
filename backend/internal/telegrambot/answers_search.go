package telegrambot

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/textsearch"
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
	// Слова-указатели: «на камере забор», «номер 136». Сами они в
	// данных не встречаются (кроме подписи «с номером»), а поиск по
	// ним уводил бы от результата. Название камеры убирается отдельно
	// (stripCameraName) — здесь только само слово «камера».
	"камера": true, "камеры": true, "камере": true, "камеру": true,
	"камерой": true, "камерах": true,
	"номер": true, "госномер": true, "госномером": true, "номерной": true,
	// Слова разговора: «кто говорил про кролика», «что сказал водитель».
	// В событиях их нет — они про то, что кто-то что-то произнёс, и требуй
	// их совпадения значило бы не найти саму фразу. «Про» — предлог,
	// которого в записи Whisper тоже не будет.
	"про": true, "говорил": true, "говорила": true, "говорили": true,
	"говорит": true, "сказал": true, "сказала": true, "сказали": true,
}

// searchSystemWords — слова, по которым вопрос про состояние системы, а не
// про прошлое. На такие отвечает сводка: «что происходит», «статус»,
// «сколько машин». Без этого списка «что происходит» ушло бы в поиск
// по архиву и получило бы «ничего не нашёл» вместо сводки.
var searchSystemWords = map[string]bool{
	"происходит": true, "дела": true, "новости": true, "статус": true,
	"работает": true, "работают": true, "сводка": true, "сколько": true,
	"помощь": true, "справка": true, "система": true, "жив": true, "жива": true,
}

// searchQuestionWords — служебные слова вопроса. В описании кадра их нет,
// а требовать их совпадения — значит не найти ничего.
var searchQuestionWords = map[string]bool{
	"что": true, "кто": true, "кого": true, "когда": true, "где": true,
	"куда": true, "откуда": true, "какой": true, "какая": true, "какие": true,
	"какое": true, "каких": true, "чем": true, "чего": true, "чём": true,
	"был": true, "была": true, "было": true, "были": true, "бывает": true,
	"ли": true, "бы": true, "же": true, "меня": true, "тебя": true,
}

// isSearchVerb отвечает, является ли слово командой поиска.
func isSearchVerb(word string) bool {
	for _, verb := range searchVerbs {
		if verb == word {
			return true
		}
	}
	return false
}

// searchPeopleWords — слова, которыми человек называет приход людей:
// «кто приходил вечером». В описании кадра таких слов нет — там
// «человек», поэтому заменяем на него: иначе поиск ничего не найдёт.
var searchPeopleWords = map[string]bool{
	"приходил": true, "приходила": true, "приходили": true,
	"пришёл": true, "пришел": true, "пришла": true, "пришли": true,
	"заходил": true, "заходили": true, "проходил": true, "прохожий": true,
	"прошёл": true, "прошел": true,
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
// Первый результат — фраза для поиска (может быть пустой, если задано
// только время: «что было вчера ночью»). explicit — человек прямо попросил
// найти («найди …»): при пустом результате такой вопрос получает честное
// «в архиве не нашёл». Для вопроса без просьбы (explicit == false) пустая
// выдача означает «пусть отвечает сводка»: «что происходит» — не поиск.
//
// Возвращает false, если вопрос не про поиск по архиву.
func searchPhrase(question string) (string, bool, bool) {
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
	// Вопрос без глагола поиска: «что было вчера ночью», «кто приходил
	// вечером», «человек с собакой». Раньше такие уходили в сводку, и
	// модель отвечала «в сводке таких данных нет», хотя события были.
	// Теперь пробуем искать, но вопросы про состояние системы оставляем
	// сводке.
	if !matched {
		for _, word := range strings.Fields(text) {
			clean := strings.Trim(word, " .,!?;:«»\"'")
			if searchSystemWords[clean] {
				return "", false, false
			}
		}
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
	// Служебные, временные и вопросительные слова выбрасываем: они не
	// помогают найти событие, но обязаны совпасть при поиске.
	kept := make([]string, 0, 4)
	people := false
	for _, word := range strings.Fields(text) {
		clean := strings.Trim(word, " .,!?;:«»\"'")
		if clean == "" || searchStopWords[clean] || searchQuestionWords[clean] {
			continue
		}
		// Глагол поиска в середине или в конце («найди», «покажи») сам по
		// себе не предмет поиска: без него «найди» без объекта не станет
		// фразой для поиска.
		if isSearchVerb(clean) {
			continue
		}
		if searchPeopleWords[clean] {
			people = true
			continue
		}
		kept = append(kept, clean)
	}
	if people {
		// Один раз, а не по разу на каждое «приходил»: в запросе двух
		// «человек» не бывает, а повтор слова только путает модель.
		kept = append(kept, "человек")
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
		// Предмета нет, но время названо: «что было вчера ночью». Ищем
		// события окна — фраза пустая.
		if _, _, hasTime := searchTimeWindow(question, time.Now()); hasTime {
			return "", matched, true
		}
		return "", false, false
	}
	return text, matched, true
}

// searchTimeWindow разбирает из вопроса окно времени.
//
// «вчера» и «сегодня» задают день, «утром» (6–12), «днём» (12–18),
// «вечером» (18–23), «ночью» (0–6) — часы суток. Если названо только
// время суток и оно ещё не наступило, берём предыдущий день: «вечером»
// утром — это вчерашний вечер.
//
// Возвращает ok=false, если время в вопросе не названо: тогда работает
// обычное окно поиска в неделю.
func searchTimeWindow(question string, now time.Time) (since, until time.Time, ok bool) {
	loc := now.Location()
	dayShift := 0
	hasDay := false
	fromHour, toHour := 0, 24
	hasPart := false
	for _, word := range strings.FieldsFunc(strings.ToLower(question), func(r rune) bool {
		return !unicode.IsLetter(r)
	}) {
		switch word {
		case "вчера":
			dayShift, hasDay = -1, true
		case "сегодня":
			dayShift, hasDay = 0, true
		case "утром", "утро":
			fromHour, toHour, hasPart = 6, 12, true
		case "днем", "днём", "день":
			fromHour, toHour, hasPart = 12, 18, true
		case "вечером", "вечер":
			fromHour, toHour, hasPart = 18, 23, true
		case "ночью", "ночь":
			fromHour, toHour, hasPart = 0, 6, true
		}
	}
	if !hasDay && !hasPart {
		return time.Time{}, time.Time{}, false
	}

	base := now
	if hasDay && dayShift < 0 {
		base = now.AddDate(0, 0, -1)
	}
	since = time.Date(base.Year(), base.Month(), base.Day(), fromHour, 0, 0, 0, loc)
	until = time.Date(base.Year(), base.Month(), base.Day(), toHour, 0, 0, 0, loc)
	// Время суток без дня и окно ещё не наступило — значит, оно про вчера.
	if !hasDay && since.After(now) {
		since = since.AddDate(0, 0, -1)
		until = until.AddDate(0, 0, -1)
	}
	if !until.After(since) {
		return time.Time{}, time.Time{}, false
	}
	return since, until, true
}

// searchWindowLabel называет окно словами для ответа: «за 17.12» или
// «за 17.12 18:00–23:00».
func searchWindowLabel(since, until time.Time) string {
	if since.Hour() == 0 && since.Minute() == 0 && until.Sub(since) == 24*time.Hour {
		return "за " + since.Format("02.01")
	}
	if since.Format("02.01") == until.Format("02.01") {
		return fmt.Sprintf("за %s %s–%s", since.Format("02.01"),
			since.Format("15:04"), until.Format("15:04"))
	}
	return fmt.Sprintf("за %s–%s", since.Format("02.01 15:04"), until.Format("02.01 15:04"))
}

// searchCamera ищет в вопросе название камеры: «на камере забор»,
// «с кухни». Нужно без области из карточки: в чате камеру называют
// словами.
//
// Разбор тот же, что у просьб про медиа (media.go): IP, точное имя,
// с допуском в одну букву (распознавание речи путает «забор»/«замор»),
// по основе слова («с курятника» → «Курятник-1»).
func (b *Bot) searchCamera(ctx context.Context, question string) *Camera {
	if b.store == nil {
		return nil
	}
	cameras, err := b.store.Cameras(ctx)
	if err != nil || len(cameras) == 0 {
		return nil
	}
	if ip := ipPattern.FindString(question); ip != "" {
		for i := range cameras {
			if cameras[i].IP == ip {
				return &cameras[i]
			}
		}
		return nil
	}
	q := normalized(question)
	var best *Camera
	for i := range cameras {
		name := normalized(cameras[i].Name)
		if len([]rune(name)) < 3 {
			continue
		}
		if strings.Contains(q, name) {
			if best == nil || len([]rune(name)) > len([]rune(normalized(best.Name))) {
				best = &cameras[i]
			}
		}
	}
	if best == nil {
		best = fuzzyCamera(question, cameras)
	}
	if best == nil {
		for i := range cameras {
			for _, word := range strings.Fields(normalized(cameras[i].Name)) {
				root := stem(word)
				if root != "" && strings.Contains(q, root) {
					best = &cameras[i]
					break
				}
			}
			if best != nil {
				break
			}
		}
	}
	return best
}

// stripCameraName убирает из фразы слова названия камеры:
// «на камере забор найти номер 136» → фраза поиска «136». Иначе
// поиск требовал бы, чтобы слово «забор» было в самом событии.
func stripCameraName(phrase, name string) string {
	if phrase == "" || name == "" {
		return phrase
	}
	names := make(map[string]bool)
	for _, word := range strings.Fields(normalized(name)) {
		if len([]rune(word)) < 3 {
			continue
		}
		names[word] = true
		if root := stem(word); root != "" {
			names[root] = true
		}
	}
	kept := make([]string, 0, 4)
	for _, word := range strings.Fields(phrase) {
		clean := normalized(word)
		if names[clean] || names[stem(clean)] {
			continue
		}
		// Падеж и опечатка распознавания речи: «заборе» против «забор».
		// Сравниваем с допуском в одну букву, как в поиске камеры.
		cameraWord := false
		for nameWord := range names {
			if textsearch.WordsClose(clean, nameWord) {
				cameraWord = true
				break
			}
		}
		if cameraWord {
			continue
		}
		kept = append(kept, word)
	}
	return strings.Join(kept, " ")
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
	phrase, explicit, ok := searchPhrase(question)
	if !ok || b.store == nil {
		return "", false
	}

	now := time.Now()
	// Камера: область из карточки или название в самом вопросе
	// («на камере забор найти номер 136»). Имя камеры из фразы убираем:
	// иначе поиск требовал бы, чтобы оно было в событии.
	if cameraID == uuid.Nil {
		if cam := b.searchCamera(ctx, question); cam != nil {
			cameraID = cam.ID
			phrase = stripCameraName(phrase, cam.Name)
		}
	}
	// Верхняя граница — сейчас: события сбитых часов камеры (встречалось
	// 2223 год) не должны попадать в выдачу «за неделю».
	since, until, hasWindow := searchTimeWindow(question, now)
	if !hasWindow {
		since = now.Add(-searchLookback)
		until = now
	}

	events, err := b.store.SearchEventsIn(ctx, phrase, since, until, 5, cameraID)
	if err != nil {
		// Ошибка поиска не повод молчать: пусть ответит сводка.
		log.Warn().Err(err).Str("query", phrase).Msg("помощник: поиск по архиву не удался")
		return "", false
	}

	if len(events) == 0 {
		// Вопрос без просьбы и без времени — не поиск, а вопрос к сводке:
		// пусть она и отвечает (раньше «что происходит» получало «ничего
		// не нашёл» или «в сводке нет данных» — оба ответа хуже сводки).
		if !explicit && !hasWindow {
			return "", false
		}
		// Честный ответ про архив, а не про сводку: человек ищет событие,
		// и «в сводке таких данных нет» звучит как «система ничего не
		// видела».
		window := "за " + periodLabel(searchLookback)
		if hasWindow {
			window = searchWindowLabel(since, until)
		}
		if phrase == "" {
			return fmt.Sprintf("В архиве %s событий не нашёл. Попробуйте назвать, кто или что было — или откройте поиск по архиву.",
				window), true
		}
		return fmt.Sprintf(
			"В архиве %s по запросу «%s» ничего не нашёл. Попробуйте назвать марку, цвет, номер, камеру — или слово, которое прозвучало, — либо откройте поиск по архиву.",
			window, phrase), true
	}

	window := "за " + periodLabel(searchLookback)
	if hasWindow {
		window = searchWindowLabel(since, until)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Нашёл в архиве %s: %d.\n", window, len(events))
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
	phrase, _, ok := searchPhrase(question)
	if !ok || b.store == nil || b.files == nil {
		return mediaResult{}
	}

	now := time.Now()
	if cameraID == uuid.Nil {
		if cam := b.searchCamera(ctx, question); cam != nil {
			cameraID = cam.ID
			phrase = stripCameraName(phrase, cam.Name)
		}
	}
	since := now.Add(-searchLookback)
	until := now
	if ws, wu, has := searchTimeWindow(question, now); has {
		since, until = ws, wu
	}
	events, err := b.store.SearchEventsIn(ctx, phrase, since, until, 5, cameraID)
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
