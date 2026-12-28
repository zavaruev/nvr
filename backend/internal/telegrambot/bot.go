// Package telegrambot — общение с системой голосом и текстом через Telegram.
//
// Зачем отдельный пакет. Уведомления (internal/notify) — это односторонний
// канал: тревога уходит оператору, и на этом разговор заканчивается. Здесь
// наоборот: сообщение приходит от человека, и система должна ответить.
// Поэтому у пакета своё состояние — смещение полученных обновлений, набор
// разрешённых чатов, сводка по системе на момент вопроса.
//
// Голос разбирается не здесь: звук уходит в детектор по NATS
// (ai.asr.transcribe), потому что модель распознавания живёт там, где есть
// видеокарта и torch. Бэкенд остаётся тонким: скачать файл, спросить модель,
// ответить человеку.
package telegrambot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/notify"
	"github.com/nvr/backend/internal/service"
	"github.com/nvr/backend/internal/watcher"
)

// Settings отдаёт настройки: из настроек уведомлений берётся токен бота,
// транспорт и прокси (если Telegram уже настроен для тревог, бот работает
// на том же токене), из настроек бота — что и как отвечать.
type Settings interface {
	GetServerSettings(ctx context.Context) (*domain.ServerSettings, error)
	GetTelegramBotSettings(ctx context.Context) (*domain.TelegramBotSettings, error)
}

// Speaker озвучивает ответ.
//
// Может быть nil: тогда бот отвечает текстом. Синтез живёт в детекторе,
// и его отсутствие не должно ломать разговор — человек всё равно получит
// ответ, просто письменно.
type Speaker interface {
	Speak(ctx context.Context, text, voice string) (audio []byte, err error)
}

// Store отдаёт то, что знает система: камеры, счётчики событий, последние
// события. Реализация — на PostgreSQL (store.go).
type Store interface {
	Cameras(ctx context.Context) ([]Camera, error)
	Summary(ctx context.Context, since time.Time) (Summary, error)
	RecentEvents(ctx context.Context, since time.Time, limit int) ([]Event, error)
	// SearchEvents ищет события по словам запроса: подпись кадра, номер,
	// имя из справочника, признаки машины. Нужен помощнику: на вопрос
	// «найди шкода октавия» сводка состояния ответить не может — в ней
	// только сегодняшние счётчики.
	//
	// until — верхняя граница окна (нулевое время — «до сейчас»): она нужна
	// вопросам про прошлое («что было вчера вечером») — без неё поиск
	// вернул бы самые свежие события недели вместо вчерашних.
	// Пустой query допустим: тогда ищутся все события окна (см. «что было
	// вчера ночью» — предмета вопроса нет, но время задано).
	SearchEvents(ctx context.Context, query string, since, until time.Time, limit int) ([]Event, error)
	// SearchEventsIn — то же в пределах одной камеры. cameraID == uuid.Nil
	// означает «по всей системе»: карточка камеры спрашивает про себя, и
	// камеру не нужно называть словами.
	SearchEventsIn(ctx context.Context, query string, since, until time.Time, limit int, cameraID uuid.UUID) ([]Event, error)
	// LatestClip и LatestSnapshot — для просьб «пришли видео с камеры».
	// nil без ошибки означает «за период ничего не было».
	LatestClip(ctx context.Context, cameraID uuid.UUID, since time.Time) (*clipRef, error)
	// ClipAt — запись камеры, в которую попало указанное время. Нужна
	// поиску: человек ищет машину по описанию, а дальше смотрит видео
	// именно того момента, а не последнюю запись камеры.
	ClipAt(ctx context.Context, cameraID uuid.UUID, at time.Time) (*clipRef, error)
	LatestSnapshot(ctx context.Context, cameraID uuid.UUID, since time.Time) (*snapshotRef, error)
}

// Transcriber превращает голосовое сообщение в текст.
type Transcriber interface {
	// Transcribe возвращает распознанный текст. Пустая строка без ошибки
	// означает «речи не разобрал».
	Transcribe(ctx context.Context, audio []byte) (string, error)
}

// Answerer отвечает на вопрос человека по сводке состояния системы.
// Может быть nil: тогда бот отвечает готовой сводкой без модели.
type Answerer interface {
	// extraPrompt — дополнительные указания из настроек («называй камеры
	// так же, как охрана»). Пустая строка означает встроенную инструкцию.
	Answer(ctx context.Context, question, contextText, extraPrompt string) (string, error)
}

// ArchiveLinker собирает ссылку на запись в интерфейсе.
//
// Может быть nil: тогда в ответе не будет ссылки, а файл и так приходит.
// Отдаём функцию, а не адрес: адрес знает сервер (с учётом public_url), и
// бот не должен собирать его у себя второй раз.
type ArchiveLinker func(cameraID uuid.UUID, at time.Time) string

// FaceRef — человек из справочника лиц.
//
// Боту нужны имя и идентификатор: имя человек назвал словами, а задача
// должна пережить переименование и слияние дублей, поэтому храним оба.
type FaceRef struct {
	ID   uuid.UUID
	Name string
}

// FaceBook отдаёт справочник лиц для разрешения имён.
//
// Может быть nil: тогда задача «сообщи о человеке Катя» не сможет найти
// идентификатор и останется только с именем — это хуже, но не ошибка.
type FaceBook interface {
	KnownFaces(ctx context.Context) ([]FaceRef, error)
}

// WatchPlanner разбирает фразу в намерение задачи наблюдения.
//
// Может быть nil: тогда работает разбор по словам, и простые фразы
// («номер 132», «Катя») всё равно понимаются.
type WatchPlanner interface {
	ParseWatch(ctx context.Context, text string) (*watcher.Intent, error)
}

// Camera — камера в сводке.
type Camera struct {
	ID      uuid.UUID
	Name    string
	Status  string
	Enabled bool
	// IP — адрес камеры. Нужен, чтобы понимать запрос «пришли видео с
	// 192.168.1.164»: человек часто помнит адрес, а не название.
	IP string
}

// FileReader читает сохранённый файл (запись или снимок).
//
// Реализация — служба хранилища: она знает и локальные пути, и MinIO.
type FileReader interface {
	ReadStoredFile(ctx context.Context, storedPath string) ([]byte, int64, error)
}

// Captioner описывает кадр. Может быть nil — тогда отправляем подпись,
// которая уже есть у события.
type Captioner interface {
	CaptionImage(ctx context.Context, jpeg []byte, model string) (string, error)
}

// CameraMCP смотрит и управляет камерой через её собственный MCP-сервер
// (MCP камеры OpenIPC, см. service/CameraMCP).
//
// Интерфейс, а не прямая служба: ответы помощника проверяются без живой
// камеры, а установка без камер OpenIPC (или со старой прошивкой) просто
// не получает эту возможность вместо того, чтобы ломать разговор.
type CameraMCP interface {
	// CallByID вызывает инструмент камеры по её идентификатору: запись с
	// токеном MCP знает только служба, в сводку для бота токен не попадает.
	CallByID(ctx context.Context, cameraID uuid.UUID, tool string, args map[string]any) (*service.CameraMCPResult, error)
}

// ClassCount — сколько событий такого класса.
type ClassCount struct {
	Class string
	Count int
}

// Summary — состояние системы за период.
type Summary struct {
	Since    time.Time
	Total    int
	ByClass  []ClassCount
	LastSeen map[string]time.Time // имя камеры → последнее событие
}

// Event — событие для сводки.
type Event struct {
	// ID и CameraID нужны поиску по архиву: по ним открывается само
	// событие и находится запись, в которой оно произошло.
	ID       uuid.UUID
	CameraID uuid.UUID
	Time     time.Time
	Camera   string
	Class    string
	Conf     float64
	Caption  string
	Matched  string
	Snapshot string
	Triggers []string
}

// Config — настройки бота.
type Config struct {
	// PollTimeout — сколько секунд Telegram держит long polling запрос.
	PollTimeout int
	// AllowedChats — чаты, которым разрешено разговаривать с ботом.
	// Пусто — разрешён только chat_id из настроек уведомлений: туда
	// система и так пишет тревоги, значит это доверенный получатель.
	AllowedChats []string
	// MaxVoiceSeconds ограничивает длину голосового. Длинную запись
	// распознавать долго, а вопрос оператора короткий.
	MaxVoiceSeconds int
	// HistoryLimit — сколько последних событий показывать модели.
	HistoryLimit int
	// SummaryPeriod — за какой период собирать сводку.
	SummaryPeriod time.Duration
	// ReplyLimit — предел длины ответа: Telegram не принимает сообщения
	// длиннее 4096 символов.
	ReplyLimit int
}

// Bot — обработчик сообщений.
type Bot struct {
	cfg      Config
	settings Settings
	store    Store
	asr      Transcriber
	tts      Speaker
	llm      Answerer

	// files и captioner нужны, чтобы присылать записи и снимки по
	// запросу. Могут быть nil: установка без хранилища отвечает, что
	// медиа недоступны, а не молчит.
	files     FileReader
	captioner Captioner
	// cameraMCP — «глаза» камеры для вопросов «что сейчас» и поворот головы.
	// nil — камеры с MCP не настроены, и такие вопросы идут обычным путём.
	cameraMCP CameraMCP
	// archiveLink собирает ссылку на запись; nil — ссылки в ответе нет.
	archiveLink  ArchiveLinker
	captionModel string

	// watch, planner и faces — задачи наблюдения. Могут быть nil: тогда
	// разговор работает как раньше, без постановки задач словами.
	watch   *watcher.Service
	planner WatchPlanner
	faces   FaceBook
	// pending — задачи, ждущие подтверждения «да/нет» в конкретном чате.
	// Хранится в памяти: перезапуск бота теряет необязанное состояние,
	// и человек просто повторит фразу — это лучше, чем неверно записать
	// задачу после сбоя.
	pendingMu sync.Mutex
	pending   map[int64]pendingWatch

	// botCfg — настройки, прочитанные циклом опроса. Кэш на один-два
	// десятка секунд: читать базу на каждое сообщение незачем, а
	// перезапускать контейнер после правки в интерфейсе — тем более.
	botCfg atomic.Value

	// mu защищает клиент Telegram: он пересоздаётся при смене прокси.
	mu      sync.Mutex
	client  *notify.Telegram
	key     string
	lastErr string
	// introduced — имя бота уже записано в журнал. Не под мьютексом:
	// пишет только цикл опроса, и только он читает.
	introduced bool
}

// New собирает бота.
//
// asr может быть nil — тогда голосовые бот не разбирает и честно просит
// написать текстом. llm может быть nil — тогда ответом служит сводка.
func New(cfg Config, settings Settings, store Store, asr Transcriber, tts Speaker, llm Answerer) *Bot {
	if cfg.PollTimeout <= 0 {
		cfg.PollTimeout = 25
	}
	if cfg.MaxVoiceSeconds <= 0 {
		cfg.MaxVoiceSeconds = 120
	}
	if cfg.HistoryLimit <= 0 {
		cfg.HistoryLimit = 8
	}
	if cfg.SummaryPeriod <= 0 {
		cfg.SummaryPeriod = 24 * time.Hour
	}
	if cfg.ReplyLimit <= 0 {
		cfg.ReplyLimit = 3500
	}
	return &Bot{
		cfg: cfg, settings: settings, store: store, asr: asr, tts: tts, llm: llm,
		pending: make(map[int64]pendingWatch),
	}
}

// WithWatch подключает задачи наблюдения и справочник лиц.
func (b *Bot) WithWatch(svc *watcher.Service, faces FaceBook) *Bot {
	b.watch = svc
	b.faces = faces
	return b
}

// WithWatchPlanner подключает разбор фразы языковой моделью.
func (b *Bot) WithWatchPlanner(p WatchPlanner) *Bot {
	b.planner = p
	return b
}

// botSettings возвращает настройки бота: из кэша опроса, а если его ещё
// нет (первое сообщение, ручной вызов) — читает из базы.
func (b *Bot) botSettings(ctx context.Context) domain.TelegramBotSettings {
	if v := b.botCfg.Load(); v != nil {
		if cfg, ok := v.(domain.TelegramBotSettings); ok {
			return cfg
		}
	}
	return b.loadBotSettings(ctx)
}

// currentBotSettings возвращает настройки без обращения к базе: для мест,
// где контекста нет. Пустой кэш — значения по умолчанию.
func (b *Bot) currentBotSettings() domain.TelegramBotSettings {
	if v := b.botCfg.Load(); v != nil {
		if cfg, ok := v.(domain.TelegramBotSettings); ok {
			return cfg
		}
	}
	return domain.DefaultTelegramBotSettings()
}

// loadBotSettings читает настройки бота и кладёт их в кэш.
func (b *Bot) loadBotSettings(ctx context.Context) domain.TelegramBotSettings {
	cfg, err := b.settings.GetTelegramBotSettings(ctx)
	if err != nil || cfg == nil {
		// База недоступна — работаем по умолчаниям: разговор важнее
		// того, чтобы показать ошибку настройки.
		return domain.DefaultTelegramBotSettings()
	}
	cfg.Normalize()
	b.botCfg.Store(*cfg)
	return *cfg
}

// WithMedia подключает хранилище и модель описания кадров.
//
// Отдельным методом, а не аргументом New: медиа — необязательная
// возможность, и старые вызовы не должны из-за неё меняться.
func (b *Bot) WithMedia(files FileReader, captioner Captioner, captionModel string) *Bot {
	b.files = files
	b.captioner = captioner
	b.captionModel = captionModel
	return b
}

// WithCameraMCP подключает разговор с камерой: «посмотри, что сейчас»,
// «поверни налево», «что умеет голова».
//
// Тоже отдельным методом и может быть не вызван: без камер OpenIPC с MCP
// помощник работает как раньше — по событиям и архиву.
func (b *Bot) WithCameraMCP(mcp CameraMCP) *Bot {
	b.cameraMCP = mcp
	return b
}

// WithArchiveLink подключает построитель ссылок на записи.
//
// Нужен, чтобы в ответе на «найди …» была кнопка «открыть в архиве»:
// найденное событие без ссылки всё равно приходится искать руками.
func (b *Bot) WithArchiveLink(link ArchiveLinker) *Bot {
	b.archiveLink = link
	return b
}

// Run опрашивает Telegram, пока не отменят контекст.
//
// Ошибки не приводят к остановке: связь с api.telegram.org в России рвётся
// регулярно, и правильная реакция — подождать и попробовать снова. В журнал
// пишется только смена состояния, чтобы ночь обрывов не забила лог.
func (b *Bot) Run(ctx context.Context) {
	var offset int64
	backoff := 5 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		// Настройки бота читаем до опроса: выключенный бот не должен
		// забирать сообщения у Telegram — иначе после включения человек
		// не получит ответа на вопрос, который задал в выключенном
		// состоянии.
		botCfg := b.loadBotSettings(ctx)
		if !botCfg.Enabled {
			b.note("бот выключен в настройках", nil)
			if !sleep(ctx, 30*time.Second) {
				return
			}
			continue
		}

		tg, token, ok := b.telegram(ctx)
		if !ok {
			// Токен ещё не задан: это штатное состояние установки без
			// Telegram, поэтому просто ждём настройки. Отдельный текст,
			// а не «связь есть»: иначе по журналу кажется, что бот
			// работает, хотя он ни разу не обращался к Telegram.
			b.note("бот ждёт токен в настройках уведомлений", nil)
			if !sleep(ctx, 30*time.Second) {
				return
			}
			continue
		}

		updates, err := tg.GetUpdates(ctx, token, offset, b.cfg.PollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.note("опрос Telegram не удался", err)
			if !sleep(ctx, backoff) {
				return
			}
			if backoff < time.Minute {
				backoff *= 2
			}
			continue
		}

		b.note("", nil)
		backoff = 5 * time.Second
		// Один раз представляемся в журнале: по имени видно, какому боту
		// писать. «Отправил — молчит» чаще всего означает, что человек
		// написал другому боту, и без @имени это не выяснить.
		if !b.introduced {
			if me, err := tg.GetMe(ctx, token); err == nil {
				log.Info().Str("bot", "@"+me.Username).Int64("bot_id", me.ID).
					Msg("Telegram-бот: опрос идёт от имени бота")
			} else {
				log.Warn().Err(err).Msg("Telegram-бот: не удалось узнать имя бота")
			}
			b.introduced = true
		}
		if len(updates) > 0 {
			log.Info().Int("updates", len(updates)).
				Msg("Telegram-бот: получены обновления")
		}

		for _, upd := range updates {
			// Смещение двигаем до обработки: если обработка упадёт, сообщение
			// уже не придёт повторно. Повторная тревога хуже пропущенной
			// здесь: человек видит, что ответа нет, и спросит снова.
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if upd.Message == nil {
				continue
			}
			b.handleMessage(ctx, tg, token, upd.Message)
		}
	}
}

// ErrNotConfigured — бот выключен или у него нет токена.
var ErrNotConfigured = errors.New("Telegram-бот не настроен")

// telegram возвращает клиент и токен по текущим настройкам.
func (b *Bot) telegram(ctx context.Context) (*notify.Telegram, string, bool) {
	settings, err := b.settings.GetServerSettings(ctx)
	if err != nil || settings == nil || !settings.Notifications.Telegram.Enabled {
		return nil, "", false
	}
	token := strings.TrimSpace(settings.Notifications.Telegram.BotToken)
	if token == "" {
		return nil, "", false
	}

	key := settings.Notifications.Telegram.Transport + "|" + settings.Notifications.Telegram.ProxyURL
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != nil && b.key == key {
		return b.client, token, true
	}

	client, err := notify.NewTelegram(settings.Notifications.Telegram.Transport, settings.Notifications.Telegram.ProxyURL)
	if err != nil {
		b.note("Telegram-бот: клиент не создан", err)
		return nil, "", false
	}
	b.client = client
	b.key = key
	return b.client, token, true
}

// settingsNow отдаёт настройки для проверки chat_id.
func (b *Bot) settingsNow(ctx context.Context) *domain.ServerSettings {
	settings, err := b.settings.GetServerSettings(ctx)
	if err != nil {
		return nil
	}
	return settings
}

// note пишет в журнал только смену состояния.
//
// Опрос идёт постоянно, и одна и та же ошибка каждые 30 секунд превратила
// бы журнал в мусор. Поэтому повтор не пишется, а восстановление связи
// отмечается отдельно — по нему видно, что перерыв закончился.
func (b *Bot) note(message string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	current := message
	if err != nil {
		current = message + ": " + err.Error()
	}
	if current == b.lastErr {
		return
	}
	b.lastErr = current

	if current == "" {
		log.Info().Msg("Telegram-бот: связь есть")
		return
	}
	log.Warn().Str("error", current).Msg("Telegram-бот")
}

// sleep ждёт указанное время; false — контекст отменён.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// chatAllowed проверяет, можно ли отвечать в этот чат.
//
// Правило простое: доверенным считается чат, куда уже уходят тревоги, и
// те, что оператор перечислил явно (в настройках бота или переменной
// окружения). Всё остальное — чужой человек, который нашёл бота: он
// получит вежливый отказ, чтобы не выяснять содержимое системы перебором.
func (b *Bot) chatAllowed(settings *domain.ServerSettings, botCfg domain.TelegramBotSettings, chatID int64) bool {
	id := formatChatID(chatID)

	for _, allowed := range b.cfg.AllowedChats {
		if strings.TrimSpace(allowed) == id {
			return true
		}
	}
	for _, allowed := range strings.Split(botCfg.AllowedChats, ",") {
		if strings.TrimSpace(allowed) == id {
			return true
		}
	}
	if settings == nil {
		return false
	}
	return strings.TrimSpace(settings.Notifications.Telegram.ChatID) == id
}

// formatChatID приводит идентификатор к тому виду, в каком его пишет оператор.
func formatChatID(id int64) string {
	return fmt.Sprintf("%d", id)
}

// describeChat называет чат для журнала: id и, если есть, имя.
func describeChat(m *notify.Message) string {
	name := m.Chat.Title
	if name == "" {
		name = strings.TrimSpace(m.Chat.FirstName + " " + m.Chat.LastName)
	}
	if name == "" {
		name = m.Chat.Username
	}
	if name == "" {
		return formatChatID(m.Chat.ID)
	}
	return fmt.Sprintf("%s (%d)", name, m.Chat.ID)
}
