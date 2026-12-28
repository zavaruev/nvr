package telegrambot

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/notify"
)

// maxASRAudioBytes — предел размера звука, который отправляется на
// распознавание. 2 МБ с base64 — это 2,7 МБ в сообщении шины, то есть
// остаётся запас до предела NATS (4 МБ).
const maxASRAudioBytes = 2 << 20

// handleMessage обрабатывает одно сообщение: голосовое, текст или команду.
func (b *Bot) handleMessage(ctx context.Context, tg *notify.Telegram, token string, m *notify.Message) {
	// Каждое входящее сообщение отмечаем в журнале. Без этой строки
	// «бот молчит» невозможно разобрать: не видно, дошло ли сообщение
	// вообще, из какого оно чата и голосовое ли это. Пишем только тип и
	// размеры — сам текст человек доверил боту, а не журналу сервера.
	log.Info().
		Str("chat", describeChat(m)).
		Str("kind", messageKind(m)).
		Int("chars", len([]rune(messageText(m)))).
		Msg("Telegram-бот: входящее сообщение")

	botCfg := b.botSettings(ctx)
	settings := b.settingsNow(ctx)
	if !b.chatAllowed(settings, botCfg, m.Chat.ID) {
		// Чужому не объясняем, что здесь есть: отвечаем коротко и
		// одинаково, чтобы по ответам нельзя было выяснить состав системы.
		log.Warn().Str("chat", describeChat(m)).Msg("Telegram-бот: сообщение из неразрешённого чата")
		_ = tg.SendMessage(ctx, token, formatChatID(m.Chat.ID),
			"Этот чат не подключён к системе. Попросите администратора добавить его в настройках уведомлений.")
		return
	}

	question, err := b.question(ctx, tg, token, m, botCfg)
	if err != nil {
		_ = tg.SendMessage(ctx, token, formatChatID(m.Chat.ID), err.Error())
		return
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return
	}

	// Локальные команды отвечают сразу и без модели: они нужны в тот
	// момент, когда модель занята или недоступна.
	if reply, ok := b.localReply(ctx, question); ok {
		// Справку голосом не читаем: она длинная, и слушать список
		// команд неудобно. Остальные ответы — как настроено.
		if reply == helpText() {
			b.send(ctx, tg, token, m.Chat.ID, reply)
			return
		}
		b.reply(ctx, tg, token, m.Chat.ID, reply)
		return
	}

	// Ответ «да/нет» на карточку задачи наблюдения. Проверяем раньше всех
	// остальных разборов: короткое «да» иначе ушло бы модели как вопрос.
	if reply, ok := b.handleWatchPending(ctx, m.Chat.ID, question); ok {
		b.send(ctx, tg, token, m.Chat.ID, reply)
		return
	}

	// Задачи наблюдения: «сообщи, когда увидишь номер 132», «мои задачи»,
	// «отмени задачу 1». Работают без модели для простых фраз.
	if reply, ok := b.watchReply(ctx, m.Chat.ID, question); ok {
		b.send(ctx, tg, token, m.Chat.ID, reply)
		return
	}

	// Вопрос «сколько» считает код, а не модель: на живом вопросе о
	// машинах модель путала события с уникальными машинами и теряла
	// грузовики (см. countAnswer).
	if reply, ok := b.countAnswer(ctx, question); ok {
		b.reply(ctx, tg, token, m.Chat.ID, reply)
		return
	}

	// «Пришли видео с курятника» — отправляем запись или снимок. Проверяем
	// после подсчёта: «сколько видео» — это вопрос о числе, а не просьба.
	// Сначала просьба про медиа вообще («пришли видео с камеры»), затем
	// поиск по описанию — он тоже отдаёт файл, но по найденному событию.
	// Текст вопроса — на уровне debug. По умолчанию его в журнале нет
	// намеренно, но при разборе «помощник не понял» без него не обойтись:
	// видно только размер сообщения. Включается уровнем журнала.
	log.Debug().Str("question", question).Msg("Telegram-бот: вопрос") // «Посмотри, что сейчас на гараже» — живой кадр с камеры через её MCP,
	// а не архив. Раньше просьб про медиа: «покажи» в просьбе про архив
	// есть, а «сейчас» — нет, и перепутать их нельзя.
	if b.lookReply(ctx, tg, token, m.Chat.ID, question) {
		return
	}
	if b.mediaReply(ctx, tg, token, m.Chat.ID, question) {
		return
	}
	// Поиск по описанию («найди шкода октавия»): если событие нашлось,
	// отправляем видео или снимок именно того момента.
	if b.searchMediaReply(ctx, tg, token, m.Chat.ID, question) {
		return
	}

	_ = tg.SendChatAction(ctx, token, formatChatID(m.Chat.ID), "typing")
	b.reply(ctx, tg, token, m.Chat.ID, b.answer(ctx, question, botCfg))
}

// reply отправляет ответ: голосом, если это включено в настройках, и
// текстом во всех остальных случаях.
//
// Текст идёт подписью к голосовому: в шумном месте человек не расслышит,
// а в тихом — не будет вчитываться. Если синтез не удался (модель не
// загружена, текст слишком длинный), ответ уходит текстом — разговор не
// должен обрываться из-за озвучки.
func (b *Bot) reply(ctx context.Context, tg *notify.Telegram, token string, chatID int64, text string) {
	botCfg := b.botSettings(ctx)

	if botCfg.VoiceReply && b.tts != nil && strings.TrimSpace(text) != "" {
		// «Записываю голосовое»: синтез занимает до нескольких секунд,
		// и без индикатора человек успевает решить, что ответа не будет.
		_ = tg.SendChatAction(ctx, token, formatChatID(chatID), "record_voice")
		audio, err := b.tts.Speak(ctx, text, botCfg.Voice)
		switch {
		case err != nil:
			log.Debug().Err(err).Msg("Telegram-бот: голосом не получилось, отвечаю текстом")
		case len(audio) == 0:
			// Пусто — не ошибка, но отправлять нечего.
		default:
			caption := text
			// Предел подписи в Telegram — 1024 символа. Длинный ответ
			// уйдёт голосом без подписи, а не оборвётся на полуслове.
			if len([]rune(caption)) > 1000 {
				caption = ""
			}
			if err := tg.SendVoice(ctx, token, formatChatID(chatID), audio, caption); err != nil {
				log.Warn().Err(err).Msg("Telegram-бот: голосовое не отправилось, отвечаю текстом")
				break
			}
			log.Info().Str("chat", formatChatID(chatID)).
				Int("chars", len([]rune(text))).Msg("Telegram-бот: ответ отправлен голосом")
			return
		}
	}

	b.send(ctx, tg, token, chatID, text)
}

// messageKind называет тип сообщения для журнала.
func messageKind(m *notify.Message) string {
	switch {
	case m.Voice != nil:
		return "voice"
	case m.Audio != nil:
		return "audio"
	case m.VideoNote != nil:
		return "video_note"
	case m.Text != "":
		return "text"
	case m.Caption != "":
		return "caption"
	}
	return "empty"
}

// messageText возвращает то, что человек написал словами. Для голосового
// это пусто: расшифровка появится позже.
func messageText(m *notify.Message) string {
	if m.Text != "" {
		return m.Text
	}
	return m.Caption
}

// question достаёт из сообщения текст вопроса, разбирая голосовое при
// необходимости.
func (b *Bot) question(ctx context.Context, tg *notify.Telegram, token string, m *notify.Message, botCfg domain.TelegramBotSettings) (string, error) {
	audio := m.Voice
	if audio == nil {
		audio = m.Audio
	}
	if audio == nil {
		audio = m.VideoNote
	}

	if audio == nil {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			text = strings.TrimSpace(m.Caption)
		}
		return text, nil
	}

	if b.asr == nil {
		return "", fmt.Errorf("голосовые сообщения не поддерживаются: распознавание речи на сервере не настроено. Напишите вопрос текстом")
	}
	limit := botCfg.MaxVoiceSeconds
	if limit <= 0 {
		limit = b.cfg.MaxVoiceSeconds
	}
	if audio.Duration > limit {
		return "", fmt.Errorf("слишком длинное голосовое (%d с): задайте вопрос короче %d секунд или напишите текстом",
			audio.Duration, limit)
	}

	// «Печатает» показываем до скачивания: распознавание занимает
	// несколько секунд, и без индикатора человек думает, что бот молчит.
	_ = tg.SendChatAction(ctx, token, formatChatID(m.Chat.ID), "typing")

	filePath, err := tg.GetFile(ctx, token, audio.FileID)
	if err != nil {
		return "", fmt.Errorf("не удалось получить голосовое из Telegram: %w", err)
	}
	data, err := tg.DownloadFile(ctx, token, filePath)
	if err != nil {
		return "", fmt.Errorf("не удалось скачать голосовое: %w", err)
	}
	// Предел на размер звука, а не только на длительность: Opus с высоким
	// битрейтом при двух минутах даёт больше, чем проходит через шину
	// (NATS принимает 4 МБ, а звук идёт в JSON и base64 прибавляет треть).
	// Лучше сказать «короче», чем получить ошибку шины в журнале.
	if len(data) > maxASRAudioBytes {
		return "", fmt.Errorf("голосовое слишком большое (%d КБ): запишите вопрос короче", len(data)/1024)
	}

	text, err := b.asr.Transcribe(ctx, data)
	if err != nil {
		log.Warn().Err(err).Str("chat", describeChat(m)).Msg("Telegram-бот: распознавание речи не удалось")
		return "", fmt.Errorf("не удалось распознать речь: %v. Напишите вопрос текстом", err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("речь не разобрал — попробуйте записать голосовое ближе к микрофону или напишите текстом")
	}

	log.Info().Str("chat", describeChat(m)).Str("text", text).
		Int64("bytes", int64(len(data))).Msg("Telegram-бот: голосовое распознано")
	return text, nil
}

// localReply отвечает на команды, которые не требуют модели.
func (b *Bot) localReply(ctx context.Context, text string) (string, bool) {
	cmd := strings.ToLower(strings.TrimSpace(text))
	// В группах Telegram приписывает к команде имя бота: /status@nvr_bot.
	if i := strings.IndexByte(cmd, '@'); i > 0 && strings.HasPrefix(cmd, "/") {
		cmd = cmd[:i]
	}

	switch cmd {
	case "/start", "/help", "помощь", "справка":
		return helpText(), true
	case "/status", "/сводка", "сводка", "что происходит", "статус":
		return b.summaryText(ctx), true
	case "/events", "/события", "события":
		return b.eventsText(ctx), true
	}
	return "", false
}

// answer отвечает на свободный вопрос: через модель, если она есть, иначе
// сводкой.
func (b *Bot) answer(ctx context.Context, question string, botCfg domain.TelegramBotSettings) string {
	// Сначала пробуем поиск по архиву: «найди шкода октавия» — вопрос про
	// прошлое, а сводка описывает только текущее состояние.
	if reply, ok := b.searchAnswer(ctx, question); ok {
		return escapeKeepTags(reply)
	}
	contextText := b.systemContext(ctx, botCfg)
	if b.llm == nil {
		// Модели нет — не притворяемся, что поняли вопрос: показываем
		// сводку, из которой человек ответит себе сам.
		return "<i>Модель не настроена, поэтому отвечаю сводкой.</i>\n\n" + contextText
	}

	answer, err := b.llm.Answer(ctx, question, contextText, botCfg.SystemPrompt)
	if err != nil {
		log.Warn().Err(err).Msg("Telegram-бот: модель не ответила")
		return "Модель сейчас недоступна. Вот сводка состояния:\n\n" + contextText
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return contextText
	}
	return escapeKeepTags(answer)
}

// send отправляет текст, разбивая его на части допустимой длины.
//
// У Telegram предел 4096 символов на сообщение. Сводка с несколькими
// камерами в него помещается, но ответ модели с перечислением событий —
// не всегда, а молча оборванный текст хуже двух сообщений.
func (b *Bot) send(ctx context.Context, tg *notify.Telegram, token string, chatID int64, text string) {
	id := formatChatID(chatID)
	chunks := splitMessage(text, b.cfg.ReplyLimit)
	for _, chunk := range chunks {
		if err := tg.SendMessage(ctx, token, id, chunk); err != nil {
			log.Warn().Err(err).Msg("Telegram-бот: не удалось отправить ответ")
			return
		}
	}
	log.Info().
		Str("chat", id).
		Int("parts", len(chunks)).
		Int("chars", len([]rune(text))).
		Msg("Telegram-бот: ответ отправлен")
}

// splitMessage режет текст по границам строк.
//
// Считаем в символах, а не в байтах: Telegram ограничивает длину
// сообщения символами, а кириллица занимает два байта. Проверка по len()
// резала бы русский текст вдвое раньше, чем нужно.
func splitMessage(text string, limit int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if limit <= 0 || len([]rune(text)) <= limit {
		return []string{text}
	}

	var chunks []string
	var current []rune

	flush := func() {
		if len(current) > 0 {
			chunks = append(chunks, string(current))
			current = nil
		}
	}

	for _, line := range strings.Split(text, "\n") {
		runes := []rune(line)
		// Одна строка длиннее лимита — режем по символам: иначе цикл
		// никогда не продвинется.
		for len(runes) > limit {
			flush()
			chunks = append(chunks, string(runes[:limit]))
			runes = runes[limit:]
		}
		if len(current)+len(runes)+1 > limit {
			flush()
		}
		if len(current) > 0 {
			current = append(current, '\n')
		}
		current = append(current, runes...)
	}
	flush()
	return chunks
}

// escapeKeepTags экранирует текст модели, сохраняя допустимые теги.
//
// Ответ модели — обычный текст, и символ «<» в нём (стрелка, «меньше»)
// сломал бы HTML-разметку: Telegram отклонил бы сообщение целиком.
// Разрешённые теги оставляем как есть — модель ими пользуется для списков.
func escapeKeepTags(text string) string {
	allowed := []string{"<b>", "</b>", "<i>", "</i>", "<u>", "</u>", "<code>", "</code>", "<pre>", "</pre>"}
	const placeholder = "\x00%d\x00"

	// Сначала прячем разрешённые теги, затем экранируем остальное и
	// возвращаем теги на место.
	saved := make([]string, 0, 8)
	for _, tag := range allowed {
		for {
			idx := strings.Index(text, tag)
			if idx < 0 {
				break
			}
			saved = append(saved, tag)
			text = text[:idx] + fmt.Sprintf(placeholder, len(saved)-1) + text[idx+len(tag):]
		}
	}

	text = html.EscapeString(text)
	for i, tag := range saved {
		text = strings.Replace(text, fmt.Sprintf(placeholder, i), tag, 1)
	}
	return text
}

// helpText — что бот умеет.
func helpText() string {
	return strings.Join([]string{
		"<b>Голосовое общение с системой</b>",
		"",
		"Спросите голосом или текстом — я отвечу по текущему состоянию:",
		"• что происходит на камерах;",
		"• были ли люди или машины за последний час;",
		"• какая камера молчит.",
		"",
		"Можно поставить задачу наблюдения — я сообщу, когда увижу:",
		"• «сообщи, когда увидишь номер 132»;",
		"• «предупреди, если появится Катя».",
		"Перед созданием я покажу карточку и попрошу подтвердить.",
		"",
		"Спросить у камеры сейчас (где включён MCP):",
		"• «посмотри, что сейчас на гараже» — кадр и его описание;",
		"• «камера поворачивается?» — что камера умеет;",
		"• «поверни налево», «следи за машиной», «останови камеру»",
		"  — на камерах с моторной головой.",
		"",
		"Команды:",
		"/status — сводка за сутки",
		"/events — последние события",
		"«мои задачи» — список задач наблюдения",
		"/help — эта справка",
		"",
		"Голосовое короче двух минут разбирается автоматически.",
	}, "\n")
}

// summaryText — сводка без модели.
func (b *Bot) summaryText(ctx context.Context) string {
	return b.systemContext(ctx, b.botSettings(ctx))
}

// eventsText — последние события без модели.
func (b *Bot) eventsText(ctx context.Context) string {
	events, err := b.store.RecentEvents(ctx, time.Now().Add(-24*time.Hour), b.cfg.HistoryLimit)
	if err != nil {
		return "Не удалось прочитать события: " + html.EscapeString(err.Error())
	}
	if len(events) == 0 {
		return "За последние сутки событий не было."
	}

	var sb strings.Builder
	sb.WriteString("<b>Последние события</b>\n")
	for _, e := range events {
		sb.WriteString("• ")
		sb.WriteString(e.Time.Format("15:04"))
		sb.WriteString(" — ")
		sb.WriteString(html.EscapeString(e.Camera))
		sb.WriteString(": ")
		sb.WriteString(classLabel(e.Class))
		if e.Matched != "" {
			sb.WriteString(", ")
			sb.WriteString(html.EscapeString(e.Matched))
		}
		if e.Caption != "" {
			sb.WriteString(" — ")
			sb.WriteString(html.EscapeString(e.Caption))
		}
		sb.WriteString("\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

// classLabel переводит класс объекта на русский: оператор спрашивает
// «были ли люди», а не «person».
func classLabel(class string) string {
	switch class {
	case "person":
		return "человек"
	case "car":
		return "машина"
	case "truck":
		return "грузовик"
	case "bus":
		return "автобус"
	case "motorcycle":
		return "мотоцикл"
	case "bicycle":
		return "велосипед"
	case "dog":
		return "собака"
	case "cat":
		return "кошка"
	case "bird":
		return "птица"
	}
	return class
}
