package telegrambot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/notify"
)

// fakeSettings отдаёт настройки с заданным чатом.
type fakeSettings struct {
	settings *domain.ServerSettings
	bot      *domain.TelegramBotSettings
	err      error
}

func (f fakeSettings) GetServerSettings(context.Context) (*domain.ServerSettings, error) {
	return f.settings, f.err
}

// GetTelegramBotSettings отдаёт те же настройки бота, что и по умолчанию,
// если тест не задал свои.
func (f fakeSettings) GetTelegramBotSettings(context.Context) (*domain.TelegramBotSettings, error) {
	cfg := domain.DefaultTelegramBotSettings()
	cfg.VoiceReply = false // в тестах сети нет: голос проверяется отдельно
	if f.bot != nil {
		cfg = *f.bot
	}
	return &cfg, nil
}

// fakeStore отдаёт заранее заданные данные.
type fakeStore struct {
	cameras []Camera
	summary Summary
	events  []Event
	clip    *clipRef
	snap    *snapshotRef
}

func (f fakeStore) Cameras(context.Context) ([]Camera, error) { return f.cameras, nil }
func (f fakeStore) Summary(context.Context, time.Time) (Summary, error) {
	return f.summary, nil
}
func (f fakeStore) RecentEvents(context.Context, time.Time, int) ([]Event, error) {
	return f.events, nil
}

// SearchEventsIn в заглушке отдаёт тот же список: проверяем маршрутизацию,
// а не фильтр по камере.
func (f fakeStore) SearchEventsIn(context.Context, string, time.Time, time.Time, int, uuid.UUID) ([]Event, error) {
	return f.events, nil
}

// SearchEvents в заглушке ищет по тому же предзаданному списку: проверяем
// маршрутизацию вопросов, а не SQL.
func (f fakeStore) SearchEvents(context.Context, string, time.Time, time.Time, int) ([]Event, error) {
	return f.events, nil
}

// ClipAt в заглушке отдаёт тот же клип: проверяем маршрутизацию вопросов,
// а не выбор записи по времени.
func (f fakeStore) ClipAt(context.Context, uuid.UUID, time.Time) (*clipRef, error) {
	return f.clip, nil
}

func (f fakeStore) LatestClip(context.Context, uuid.UUID, time.Time) (*clipRef, error) {
	return f.clip, nil
}

func (f fakeStore) LatestSnapshot(context.Context, uuid.UUID, time.Time) (*snapshotRef, error) {
	return f.snap, nil
}

// fakeASR возвращает заданный текст.
type fakeASR struct {
	text string
	err  error
	saw  int
}

func (f *fakeASR) Transcribe(context.Context, []byte) (string, error) {
	f.saw++
	return f.text, f.err
}

// fakeLLM запоминает вопрос и отдаёт ответ.
type fakeLLM struct {
	question string
	context  string
	extra    string
	answer   string
	err      error
}

func (f *fakeLLM) Answer(_ context.Context, question, contextText, extraPrompt string) (string, error) {
	f.question = question
	f.context = contextText
	f.extra = extraPrompt
	return f.answer, f.err
}

func settingsWithChat(chatID string, enabled bool) *domain.ServerSettings {
	s := &domain.ServerSettings{}
	s.Notifications.Telegram.Enabled = enabled
	s.Notifications.Telegram.BotToken = "TOKEN"
	s.Notifications.Telegram.ChatID = chatID
	return s
}

// TestChatAllowed проверяет правило доступа: доверенным считается чат
// уведомлений и явно перечисленные.
func TestChatAllowed(t *testing.T) {
	bot := New(Config{AllowedChats: []string{"-100999"}}, fakeSettings{}, fakeStore{}, nil, nil, nil)

	settings := settingsWithChat("123456", true)

	botCfg := bot.botSettings(context.Background())
	if !bot.chatAllowed(settings, botCfg, 123456) {
		t.Error("чат уведомлений должен быть разрешён")
	}
	if !bot.chatAllowed(settings, botCfg, -100999) {
		t.Error("чат из списка должен быть разрешён")
	}
	if bot.chatAllowed(settings, botCfg, 555) {
		t.Error("посторонний чат не должен быть разрешён")
	}
	if bot.chatAllowed(nil, botCfg, 123456) {
		t.Error("без настроек доступа быть не должно")
	}
}

// TestLocalReplyHelp: команда /help отвечает без модели и без базы.
func TestLocalReplyHelp(t *testing.T) {
	bot := New(Config{}, fakeSettings{}, fakeStore{}, nil, nil, nil)

	reply, ok := bot.localReply(context.Background(), "/help")
	if !ok || !strings.Contains(reply, "Голосовое общение") {
		t.Fatalf("справка не сформирована: ok=%v, %q", ok, reply)
	}

	// В группе Telegram приписывает имя бота: /status@nvr_bot.
	if _, ok := bot.localReply(context.Background(), "/status@nvr_bot"); !ok {
		t.Error("команда с именем бота не распознана")
	}
}

// TestQuestionRejectsLongVoice: длинное голосовое не скачиваем вовсе.
func TestQuestionRejectsLongVoice(t *testing.T) {
	asr := &fakeASR{text: "привет"}
	bot := New(Config{MaxVoiceSeconds: 30}, fakeSettings{}, fakeStore{}, asr, nil, nil)

	msg := &notify.Message{
		Chat:  notify.Chat{ID: 1},
		Voice: &notify.FileRef{FileID: "V", Duration: 300},
	}

	_, err := bot.question(context.Background(), nil, "TOKEN", msg, bot.botSettings(context.Background()))
	if err == nil {
		t.Fatal("ожидался отказ")
	}
	if !strings.Contains(err.Error(), "слишком длинное") {
		t.Errorf("непонятный отказ: %v", err)
	}
	if asr.saw != 0 {
		t.Error("распознавание не должно запускаться")
	}
}

// TestQuestionWithoutASR просит написать текстом, если модели речи нет.
func TestQuestionWithoutASR(t *testing.T) {
	bot := New(Config{}, fakeSettings{}, fakeStore{}, nil, nil, nil)
	msg := &notify.Message{
		Chat:  notify.Chat{ID: 1},
		Voice: &notify.FileRef{FileID: "V", Duration: 3},
	}

	_, err := bot.question(context.Background(), nil, "TOKEN", msg, bot.botSettings(context.Background()))
	if err == nil || !strings.Contains(err.Error(), "текстом") {
		t.Fatalf("ожидалась подсказка написать текстом, получено: %v", err)
	}
}

// TestAnswerUsesLLM: вопрос уходит модели вместе со сводкой.
func TestAnswerUsesLLM(t *testing.T) {
	store := fakeStore{
		cameras: []Camera{{Name: "Двор", Status: "online", Enabled: true}},
		summary: Summary{
			Total:   12,
			ByClass: []ClassCount{{Class: "person", Count: 9}, {Class: "car", Count: 3}},
		},
	}
	llm := &fakeLLM{answer: "Во дворе было 9 человек."}
	bot := New(Config{}, fakeSettings{}, store, nil, nil, llm)

	reply := bot.answer(context.Background(), "что было во дворе", bot.botSettings(context.Background()))

	if reply != "Во дворе было 9 человек." {
		t.Errorf("ответ = %q", reply)
	}
	if !strings.Contains(llm.context, "человек — 9") {
		t.Errorf("в сводке нет счётчиков: %q", llm.context)
	}
	if !strings.Contains(llm.context, "Камеры: 1 работают") {
		t.Errorf("в сводке нет камер: %q", llm.context)
	}
	if llm.question != "что было во дворе" {
		t.Errorf("вопрос искажён: %q", llm.question)
	}
}

// TestAnswerWithoutLLMFallsBackToSummary: без модели показываем сводку.
func TestAnswerWithoutLLMFallsBackToSummary(t *testing.T) {
	store := fakeStore{summary: Summary{Total: 5, ByClass: []ClassCount{{Class: "car", Count: 5}}}}
	bot := New(Config{}, fakeSettings{}, store, nil, nil, nil)

	reply := bot.answer(context.Background(), "что там", bot.botSettings(context.Background()))
	if !strings.Contains(reply, "Модель не настроена") {
		t.Errorf("нет пояснения про модель: %q", reply)
	}
	if !strings.Contains(reply, "машина — 5") {
		t.Errorf("нет сводки: %q", reply)
	}
}

// TestAnswerOnLLMError показывает сводку вместо пустоты.
func TestAnswerOnLLMError(t *testing.T) {
	store := fakeStore{summary: Summary{Total: 1, ByClass: []ClassCount{{Class: "dog", Count: 1}}}}
	bot := New(Config{}, fakeSettings{}, store, nil, nil, &fakeLLM{err: errors.New("нет связи")})

	reply := bot.answer(context.Background(), "кто во дворе", bot.botSettings(context.Background()))
	if !strings.Contains(reply, "недоступна") || !strings.Contains(reply, "собака — 1") {
		t.Errorf("ответ без сводки: %q", reply)
	}
}

// TestSplitMessage: длинный текст режется по строкам, ничего не теряя.
func TestSplitMessage(t *testing.T) {
	text := strings.Join([]string{
		strings.Repeat("а", 40),
		strings.Repeat("б", 40),
		strings.Repeat("в", 40),
	}, "\n")

	chunks := splitMessage(text, 90)
	if len(chunks) < 2 {
		t.Fatalf("текст не разбит: %v", chunks)
	}
	for _, c := range chunks {
		// Предел считается в символах: кириллица занимает два байта,
		// и проверка по len() ругалась бы на корректную часть.
		if len([]rune(c)) > 90 {
			t.Errorf("часть длиннее предела: %d символов", len([]rune(c)))
		}
	}
	joined := strings.Join(chunks, "\n")
	if joined != text {
		t.Errorf("текст искажён:\n%q\n%q", joined, text)
	}
}

// TestSplitMessageSingleLongLine: строка длиннее предела тоже режется.
func TestSplitMessageSingleLongLine(t *testing.T) {
	chunks := splitMessage(strings.Repeat("я", 250), 100)
	if len(chunks) != 3 {
		t.Fatalf("частей %d, ожидалось 3", len(chunks))
	}
	if len([]rune(strings.Join(chunks, ""))) != 250 {
		t.Error("символы потеряны")
	}
}

// TestEscapeKeepTags: пользовательские «<» не ломают разметку, а <b> живёт.
func TestEscapeKeepTags(t *testing.T) {
	got := escapeKeepTags("<b>Двор</b>: 5 < 10 и A&B")
	if !strings.Contains(got, "<b>Двор</b>") {
		t.Errorf("тег потерян: %q", got)
	}
	if strings.Contains(got, "< 10") {
		t.Errorf("неэкранированный «<»: %q", got)
	}
	if !strings.Contains(got, "&amp;") {
		t.Errorf("амперсанд не экранирован: %q", got)
	}
}

// TestSystemContextMentionsOffline: молчащие камеры попадают в сводку.
func TestSystemContextMentionsOffline(t *testing.T) {
	store := fakeStore{
		cameras: []Camera{
			{Name: "Двор", Status: "online", Enabled: true},
			{Name: "Калитка", Status: "offline", Enabled: true},
		},
		summary: Summary{Total: 2, ByClass: []ClassCount{{Class: "person", Count: 2}}},
	}
	bot := New(Config{}, fakeSettings{}, store, nil, nil, nil)

	text := bot.systemContext(context.Background(), bot.botSettings(context.Background()))
	if !strings.Contains(text, "1 работают, 1 не на связи") {
		t.Errorf("нет счёта камер: %q", text)
	}
	if !strings.Contains(text, "Калитка") {
		t.Errorf("нет имени пропавшей камеры: %q", text)
	}
}

// TestTransportLine: на вопрос «сколько машин» в сводке есть готовое
// число событий транспорта с оговоркой, что это не уникальные машины.
func TestTransportLine(t *testing.T) {
	line := transportLine([]ClassCount{
		{Class: "person", Count: 900},
		{Class: "car", Count: 340},
		{Class: "truck", Count: 71},
		{Class: "bus", Count: 3},
	})
	if !strings.Contains(line, "414 событий") {
		t.Errorf("итог неверен: %q", line)
	}
	if !strings.Contains(line, "машины 340") || !strings.Contains(line, "грузовики 71") {
		t.Errorf("разбивка неверна: %q", line)
	}
	if !strings.Contains(line, "не уникальные машины") {
		t.Errorf("нет оговорки про события: %q", line)
	}

	if got := transportLine([]ClassCount{{Class: "person", Count: 5}}); got != "" {
		t.Errorf("без транспорта строка не нужна: %q", got)
	}
}

// TestSystemContextHasTransport: строка про транспорт попадает в сводку,
// которую видит и модель, и человек.
func TestSystemContextHasTransport(t *testing.T) {
	store := fakeStore{summary: Summary{
		Total:   10,
		ByClass: []ClassCount{{Class: "car", Count: 8}, {Class: "truck", Count: 2}},
	}}
	bot := New(Config{}, fakeSettings{}, store, nil, nil, nil)

	text := bot.systemContext(context.Background(), bot.botSettings(context.Background()))
	if !strings.Contains(text, "Транспорт: 10 событий") {
		t.Errorf("в сводке нет строки про транспорт: %q", text)
	}
}

// TestCountAnswerCars: на «сколько машин» код отвечает сам, без модели.
func TestCountAnswerCars(t *testing.T) {
	store := fakeStore{summary: Summary{
		Total: 1462,
		ByClass: []ClassCount{
			{Class: "person", Count: 901},
			{Class: "car", Count: 340},
			{Class: "truck", Count: 71},
			{Class: "bus", Count: 3},
			{Class: "motorcycle", Count: 4},
		},
	}}
	bot := New(Config{SummaryPeriod: 24 * time.Hour}, fakeSettings{}, store, nil, nil, nil)

	reply, ok := bot.countAnswer(context.Background(), "Сколько машин сегодня проехало?")
	if !ok {
		t.Fatal("вопрос про количество не распознан")
	}
	// 340 + 71 + 3 + 4 — весь транспорт, а не только легковые.
	if !strings.Contains(reply, "418 событий транспорта") {
		t.Errorf("нет общего числа: %q", reply)
	}
	if !strings.Contains(reply, "грузовики 71") {
		t.Errorf("потеряны грузовики: %q", reply)
	}
	if !strings.Contains(reply, "не уникальные машины") {
		t.Errorf("нет оговорки про события: %q", reply)
	}
	// «Сегодня» — это с начала суток, а не последние 24 часа.
	if !strings.HasPrefix(reply, "Сегодня — ") {
		t.Errorf("период назван неверно: %q", reply)
	}
}

// TestCountAnswerWithoutToday: без слова «сегодня» — скользящее окно.
func TestCountAnswerWithoutToday(t *testing.T) {
	store := fakeStore{summary: Summary{ByClass: []ClassCount{{Class: "car", Count: 5}}}}
	bot := New(Config{SummaryPeriod: 24 * time.Hour}, fakeSettings{}, store, nil, nil, nil)

	reply, ok := bot.countAnswer(context.Background(), "сколько машин проехало")
	if !ok || !strings.HasPrefix(reply, "За сутки — ") {
		t.Fatalf("ответ = %q", reply)
	}
}

// TestCountAnswerPeople: склонение и падеж не ломаются на людях.
func TestCountAnswerPeople(t *testing.T) {
	store := fakeStore{summary: Summary{ByClass: []ClassCount{{Class: "person", Count: 901}}}}
	bot := New(Config{SummaryPeriod: 24 * time.Hour}, fakeSettings{}, store, nil, nil, nil)

	reply, ok := bot.countAnswer(context.Background(), "сколько человек было")
	if !ok {
		t.Fatal("не распознан вопрос про людей")
	}
	if !strings.Contains(reply, "люди — 901 событие") {
		t.Errorf("ответ = %q", reply)
	}
}

// TestCountAnswerTotals: «сколько событий» — общий итог.
func TestCountAnswerTotals(t *testing.T) {
	store := fakeStore{summary: Summary{
		Total:   12,
		ByClass: []ClassCount{{Class: "person", Count: 9}, {Class: "car", Count: 3}},
	}}
	bot := New(Config{SummaryPeriod: 24 * time.Hour}, fakeSettings{}, store, nil, nil, nil)

	reply, ok := bot.countAnswer(context.Background(), "сколько всего событий")
	if !ok || !strings.Contains(reply, "12 событий") {
		t.Fatalf("ответ = %q", reply)
	}
}

// TestCountAnswerSkipsNonCount: обычный вопрос уходит модели.
func TestCountAnswerSkipsNonCount(t *testing.T) {
	bot := New(Config{}, fakeSettings{}, fakeStore{}, nil, nil, nil)

	if _, ok := bot.countAnswer(context.Background(), "что происходит во дворе"); ok {
		t.Error("вопрос без числа должен уходить модели")
	}
	if _, ok := bot.countAnswer(context.Background(), "сколько времени"); ok {
		t.Error("«сколько времени» — не про количество объектов")
	}
}

// TestPlural: формы слова по числу.
func TestPlural(t *testing.T) {
	cases := map[int]string{1: "событие", 2: "события", 5: "событий", 11: "событий", 21: "событие", 112: "событий"}
	for n, want := range cases {
		if got := plural(n, "событие", "события", "событий"); got != want {
			t.Errorf("plural(%d) = %q, ожидалось %q", n, got, want)
		}
	}
}

// TestHumanAgo: давность читается человеком.
func TestHumanAgo(t *testing.T) {
	cases := map[time.Duration]string{
		10 * time.Second: "только что",
		5 * time.Minute:  "5 мин назад",
		3 * time.Hour:    "3 ч назад",
		50 * time.Hour:   "2 дн назад",
	}
	for d, want := range cases {
		if got := humanAgo(d); got != want {
			t.Errorf("humanAgo(%v) = %q, ожидалось %q", d, got, want)
		}
	}
}

// TestPeriodLabel: период называется словом, а не «24 ч 0 мин».
func TestPeriodLabel(t *testing.T) {
	if got := periodLabel(24 * time.Hour); got != "сутки" {
		t.Errorf("сутки названы как %q", got)
	}
	if got := periodLabel(2 * time.Hour); got != "2 ч" {
		t.Errorf("часы названы как %q", got)
	}
}
