package service

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// Озвучка на динамик камеры: текст → речь → обратный аудиоканал.
//
// Зачем отдельный сервис, а не вызов из обработчика. Синтез занимает
// доли секунды на видеокарте и до нескольких секунд на процессоре, а
// проигрывание — ровно столько, сколько длится фраза. Держать HTTP-запрос
// всё это время нельзя: оператор нажал «сказать» и ждёт подтверждения, а
// не завершения фразы. Поэтому запрос только ставит фразу в очередь.
//
// Зачем очередь на камеру. Обратный канал у камеры один: два ffmpeg
// одновременно в один и тот же путь `<id>_talk` не уживутся, второй
// получит отказ публикации. Очередь гарантирует, что фразы не наложатся
// друг на друга и не потеряются.

// Пределы, подобранные по опыту уличной озвучки.
const (
	// MaxSpeakChars — длина фразы. Охрана говорит коротко: «уходите,
	// территория под охраной». Всё длиннее человек на улице не разберёт,
	// а камера будет «вещать» полминуты, занимая динамик.
	MaxSpeakChars = 300

	// speakQueueLimit — сколько фраз ждёт в очереди. Если событий больше,
	// очередь копится быстрее, чем проигрывается, и камера начинает
	// говорить без остановки. Лишние фразы отбрасываем: лучше пропустить
	// повтор, чем превратить динамик в радио.
	speakQueueLimit = 3

	// speakGap — пауза между фразами. Камера доигрывает последние
	// несколько сотен миллисекунд из своего буфера уже после того, как мы
	// закрыли поток; без паузы следующая фраза начинается на «хвосте»
	// предыдущей.
	speakGap = 600 * time.Millisecond

	// talkSampleRate — частота G.711. Телефонный кодек, который принимают
	// почти все камеры; синтез идёт в 48 кГц, поэтому пересчёт обязателен.
	talkSampleRate = 8000
)

// ErrNoSpeaker — у камеры нет динамика.
var ErrNoSpeaker = fmt.Errorf("у камеры нет динамика (обратный аудиоканал не поддерживается)")

// SpeechSynthesizer превращает текст в аудиофайл с речью.
//
// Интерфейс, а не клиент NATS: сервис озвучки не должен знать, где живёт
// синтез, — в детекторе на видеокарте или во внешнем процессе. Формат
// файла у реализаций разный (детектор отдаёт OGG/Opus, внешний silero —
// WAV или OGG), поэтому контейнер определяет ffmpeg по заголовку, а не
// по обещанию вызывающего.
type SpeechSynthesizer interface {
	Speak(ctx context.Context, text, voice string) ([]byte, error)
}

// speakItem — одна фраза в очереди.
type speakItem struct {
	text  string
	voice string
	// audio — уже синтезированный файл речи, если его подготовили до
	// очереди (ручная озвучка): play не синтезирует повторно. Пусто —
	// синтезировать в момент проигрывания (сценарии Enqueue).
	audio []byte
	// done закрывается после попытки проигрывания (успешной или нет).
	// Нужен только тестам и диагностике: HTTP-запрос его не ждёт.
	done chan error
}

// SpeakService озвучивает текст на динамике камеры.
type SpeakService struct {
	tts   SpeechSynthesizer
	audio *AudioService

	// cameraURL отдаёт прямой RTSP-адрес камеры с учётными данными. По нему
	// открывается обратный канал: через go2rtc звук до динамика не доходит.
	cameraURL func(cameraID uuid.UUID) string

	// speakerCheck отвечает, принимает ли камера звук. Проверка идёт по
	// прямому адресу камеры через ONVIF и занимает секунды, поэтому
	// результат кешируется: у камеры наличие динамика не меняется.
	speakerCheck func(cameraID uuid.UUID) bool

	mu      sync.Mutex
	queues  map[uuid.UUID]*speakQueue
	checked map[uuid.UUID]speakerCache
}

type speakerCache struct {
	ok bool
	at time.Time
}

type speakQueue struct {
	items   []speakItem
	running bool
	// cancelled отменяет текущее проигрывание при выключении сервиса.
	ctx context.Context
}

// NewSpeakService создаёт сервис озвучки.
// audio может быть nil — тогда сервис отвечает отказом на всё.
func NewSpeakService(tts SpeechSynthesizer, audio *AudioService) *SpeakService {
	return &SpeakService{
		tts:     tts,
		audio:   audio,
		queues:  make(map[uuid.UUID]*speakQueue),
		checked: make(map[uuid.UUID]speakerCache),
	}
}

// WithSpeakerCheck подключает проверку наличия динамика у камеры.
func (s *SpeakService) WithSpeakerCheck(fn func(cameraID uuid.UUID) bool) *SpeakService {
	s.speakerCheck = fn
	return s
}

// WithCameraURL подключает источник прямых адресов камер для открытия
// обратного канала.
func (s *SpeakService) WithCameraURL(fn func(cameraID uuid.UUID) string) *SpeakService {
	s.cameraURL = fn
	return s
}

// Available сообщает, работает ли озвучка в принципе.
// Интерфейс показывает или прячет кнопку по этому признаку.
func (s *SpeakService) Available() bool {
	return s != nil && s.tts != nil
}

// HasSpeaker сообщает, есть ли у камеры динамик. Результат кешируется на
// десять минут: проверка ходит на камеру по ONVIF.
func (s *SpeakService) HasSpeaker(cameraID uuid.UUID) bool {
	if s == nil || s.speakerCheck == nil {
		// Проверять нечем — не мешаем: пусть камера сама откажет в
		// публикации, а оператор увидит ошибку в ответе.
		return true
	}

	s.mu.Lock()
	if c, ok := s.checked[cameraID]; ok && time.Since(c.at) < 10*time.Minute {
		s.mu.Unlock()
		return c.ok
	}
	s.mu.Unlock()

	ok := s.speakerCheck(cameraID)

	s.mu.Lock()
	s.checked[cameraID] = speakerCache{ok: ok, at: time.Now()}
	s.mu.Unlock()
	return ok
}

// SpeakResult — итог постановки фразы в очередь.
type SpeakResult struct {
	// Seconds — оценка длительности: по ней интерфейс показывает, сколько
	// камера будет говорить, и не даёт нажать «сказать» повторно зря.
	Seconds float64
	// Queued — сколько фраз впереди, включая эту.
	Queued int
}

// Speak синтезирует фразу, ставит её в очередь и возвращает ответ.
//
// Ручная озвучка синтезирует ДО ответа: ошибка синтеза (голос не того
// языка, сервис недоступен) возвращается оператору и показывается в
// интерфейсе, а не только пишется в лог уже после 202. Проигрывание
// по-прежнему асинхронно — его длительности HTTP-запрос не ждёт.
func (s *SpeakService) Speak(ctx context.Context, cameraID uuid.UUID, text, voice string) (SpeakResult, error) {
	if !s.Available() {
		return SpeakResult{}, fmt.Errorf("озвучка недоступна: синтез речи не настроен")
	}

	text = strings.TrimSpace(text)
	if text == "" {
		return SpeakResult{}, fmt.Errorf("пустой текст")
	}
	if n := len([]rune(text)); n > MaxSpeakChars {
		return SpeakResult{}, fmt.Errorf("текст длиннее %d символов: %d", MaxSpeakChars, n)
	}
	if !s.HasSpeaker(cameraID) {
		return SpeakResult{}, ErrNoSpeaker
	}

	audio, err := s.fetchAudio(ctx, text, voice)
	if err != nil {
		return SpeakResult{}, err
	}

	item := speakItem{text: text, voice: voice, audio: audio, done: make(chan error, 1)}

	s.mu.Lock()
	q, ok := s.queues[cameraID]
	if !ok {
		q = &speakQueue{ctx: context.Background()}
		s.queues[cameraID] = q
	}
	if len(q.items) >= speakQueueLimit {
		s.mu.Unlock()
		return SpeakResult{}, fmt.Errorf("очередь озвучки на камере заполнена (%d фраз)", speakQueueLimit)
	}
	q.items = append(q.items, item)
	queued := len(q.items)
	launch := !q.running
	if launch {
		q.running = true
	}
	s.mu.Unlock()

	if launch {
		go s.drain(cameraID, q)
	}

	// Оценка длительности по числу символов: 13–15 знаков в секунду для
	// русской речи в нормальном темпе. Точное значение придёт от синтеза,
	// но интерфейсу оно нужно сразу.
	seconds := float64(len([]rune(text))) / 14.0
	return SpeakResult{Seconds: seconds, Queued: queued}, nil
}

// Enqueue ставит фразу и ждёт результата. Нужен сценариям охраны, где
// важно не копить ошибки молча, и тестам.
func (s *SpeakService) Enqueue(ctx context.Context, cameraID uuid.UUID, text, voice string, wait time.Duration) error {
	if !s.Available() {
		return fmt.Errorf("озвучка недоступна")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) > MaxSpeakChars {
		text = string([]rune(text)[:MaxSpeakChars])
	}
	if !s.HasSpeaker(cameraID) {
		return ErrNoSpeaker
	}

	item := speakItem{text: text, voice: voice, done: make(chan error, 1)}

	s.mu.Lock()
	q, ok := s.queues[cameraID]
	if !ok {
		q = &speakQueue{ctx: context.Background()}
		s.queues[cameraID] = q
	}
	if len(q.items) >= speakQueueLimit {
		s.mu.Unlock()
		// Для сценария переполнение — не ошибка: это признак того, что
		// камера уже говорит по другому событию.
		return nil
	}
	q.items = append(q.items, item)
	launch := !q.running
	if launch {
		q.running = true
	}
	s.mu.Unlock()

	if launch {
		go s.drain(cameraID, q)
	}
	// Журнал нужен сценариям: правило охраны не отвечает HTTP-запросу, и
	// без этой строки в логе нельзя понять, дошла ли фраза до камеры.
	log.Info().Str("camera_id", cameraID.String()[:8]).Str("text", text).
		Msg("озвучка поставлена в очередь")

	if wait <= 0 {
		return nil
	}
	select {
	case err := <-item.done:
		return err
	case <-time.After(wait):
		return nil
	}
}

// Пределы сценария «сказать на нескольких камерах».
const (
	// maxSpeakRepeat — сколько раз повторять фразу. Пять — уже навязчиво:
	// человек у калитки успевает уйти, а динамик продолжает говорить.
	maxSpeakRepeat = 5
	// maxSpeakDelay — пауза перед фразой.
	maxSpeakDelay = 10 * time.Minute
	// speakManyTimeout — общий срок сценария: повторы и паузы не должны
	// жить дольше, чем актуален повод.
	speakManyTimeout = 15 * time.Minute
)

// SpeakMany произносит фразу на нескольких камерах, при необходимости
// несколько раз и с задержкой.
//
// Зачем отдельный метод, а не цикл в вызывающем коде. Правило охраны
// не должно ждать, пока камеры проговорят: пауза между повторами и
// проигрывание занимают десятки секунд. Всё это живёт в горутине, а
// вызывающий получает ответ сразу и видит в журнале, что поставлено
// в очередь.
func (s *SpeakService) SpeakMany(ctx context.Context, cameras []uuid.UUID, text, voice string, repeat int, delay time.Duration) error {
	if !s.Available() {
		return fmt.Errorf("озвучка недоступна")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) > MaxSpeakChars {
		text = string([]rune(text)[:MaxSpeakChars])
	}
	if repeat < 1 {
		repeat = 1
	}
	if repeat > maxSpeakRepeat {
		repeat = maxSpeakRepeat
	}
	if delay < 0 {
		delay = 0
	}
	if delay > maxSpeakDelay {
		delay = maxSpeakDelay
	}

	// Камеры без динамика отбрасываем заранее: одна такая камера не должна
	// отменять фразу на остальных.
	playable := make([]uuid.UUID, 0, len(cameras))
	seen := make(map[uuid.UUID]bool, len(cameras))
	for _, id := range cameras {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		if !s.HasSpeaker(id) {
			log.Warn().Str("camera_id", id.String()[:8]).
				Msg("озвучка: у камеры нет динамика, пропускаем")
			continue
		}
		playable = append(playable, id)
	}
	if len(playable) == 0 {
		return ErrNoSpeaker
	}

	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), speakManyTimeout)
		defer cancel()

		if delay > 0 {
			select {
			case <-runCtx.Done():
				return
			case <-time.After(delay):
			}
		}

		// Пауза между повторами — по оценке длительности фразы: 14 знаков
		// в секунду и секунда запаса на «хвост» из буфера камеры.
		phrase := time.Duration(len([]rune(text))/14)*time.Second + time.Second

		for i := 0; i < repeat; i++ {
			for _, id := range playable {
				if err := s.Enqueue(runCtx, id, text, voice, 0); err != nil {
					log.Warn().Err(err).Str("camera_id", id.String()[:8]).
						Msg("озвучка на камере не поставлена в очередь")
				}
			}
			if i+1 < repeat {
				select {
				case <-runCtx.Done():
					return
				case <-time.After(phrase):
				}
			}
		}
	}()
	return nil
}

// drain последовательно проигрывает фразы одной камеры.
func (s *SpeakService) drain(cameraID uuid.UUID, q *speakQueue) {
	for {
		s.mu.Lock()
		if len(q.items) == 0 {
			q.running = false
			// Пустую очередь убираем, чтобы карта не росла на установках
			// с десятками камер.
			if s.queues[cameraID] == q {
				delete(s.queues, cameraID)
			}
			s.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items = q.items[1:]
		s.mu.Unlock()

		err := s.play(q.ctx, cameraID, item.text, item.voice, item.audio)
		select {
		case item.done <- err:
		default:
		}
		if err != nil {
			log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).
				Msg("озвучка на динамик камеры не удалась")
		}

		// Пауза между фразами: даём камере доиграть буфер. Если очередь
		// пуста, пауза не нужна — следующая фраза придёт с новой сессией.
		s.mu.Lock()
		empty := len(q.items) == 0
		s.mu.Unlock()
		if !empty {
			time.Sleep(speakGap)
		}
	}
}

// play проигрывает фразу на динамике камеры.
//
// audio — уже синтезированный файл (ручная озвучка из Speak), пустой —
// синтезировать здесь (сценарии Enqueue).
func (s *SpeakService) play(ctx context.Context, cameraID uuid.UUID, text, voice string, audio []byte) error {
	// Пустой голос не подменяем русским дефолтом: синтезатор сам
	// выбирает голос языка текста (у детектора это aidar из его env,
	// у внешнего сервиса — дефолт языка). Подмена здесь превращала
	// английскую фразу с «голосом по умолчанию» в чужой голос и отказ.
	// Не перебиваем оператора: если он сейчас говорит через двустороннюю
	// связь, ждём. Его слова важнее автоматической фразы, и камера всё
	// равно не примет два потока одновременно.
	if s.audio != nil {
		deadline := time.Now().Add(30 * time.Second)
		for s.audio.IsTalking(cameraID) {
			if time.Now().After(deadline) {
				return fmt.Errorf("динамик занят разговором оператора")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
	}

	// Адрес камеры нужен ДО синтеза: по нему узнаётся, в каком законе
	// сжатия камера ждёт звук (µ-law или A-law). Синтезировать впустую
	// ради отказа было бы лишней работой на видеокарте.
	if s.cameraURL == nil {
		return fmt.Errorf("не задан источник адресов камер")
	}
	rawURL := s.cameraURL(cameraID)
	if rawURL == "" {
		return fmt.Errorf("нет адреса камеры")
	}

	session, err := OpenBackchannel(ctx, rawURL)
	if err != nil {
		return err
	}
	// Сессию закрываем всегда: иначе камера держит её до таймаута и не
	// пускает следующую фразу.
	defer session.Close()

	if len(audio) == 0 {
		audio, err = s.fetchAudio(ctx, text, voice)
		if err != nil {
			return err
		}
	}
	audio, err = transcodeG711(ctx, audio, session.Mulaw())
	if err != nil {
		return err
	}

	if err := streamG711(ctx, session, audio); err != nil {
		return err
	}

	// Камера доигрывает из буфера уже после последнего пакета: без паузы
	// обрезается последнее слово.
	select {
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
	return nil
}

// fetchAudio синтезирует фразу выбранным синтезатором и возвращает
// аудиофайл как есть (контейнер у реализаций разный: OGG у детектора,
// WAV/OGG у внешнего silero — разбирает transcodeG711).
func (s *SpeakService) fetchAudio(ctx context.Context, text, voice string) ([]byte, error) {
	raw, err := s.tts.Speak(ctx, text, voice)
	if err != nil {
		return nil, fmt.Errorf("синтез речи: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("синтез вернул пустой звук")
	}
	return raw, nil
}

// sniffAudioFormat определяет контейнер аудио по сигнатуре заголовка.
// Вход ffmpeg ограничивается этими двумя форматами явно: синтезатор
// задаётся конфигурацией установки, и его ответ не должен расширять
// поверхность разбора своим произвольным содержимым.
func sniffAudioFormat(b []byte) (string, error) {
	switch {
	case len(b) >= 4 && string(b[:4]) == "RIFF":
		return "wav", nil
	case len(b) >= 4 && string(b[:4]) == "OggS":
		return "ogg", nil
	default:
		return "", fmt.Errorf("синтезатор вернул звук в неподдерживаемом формате (%d байт)", len(b))
	}
}

// transcodeG711 приводит аудиофайл от синтезатора к G.711 —
// в таком виде звук принимает обратный канал камеры.
func transcodeG711(ctx context.Context, raw []byte, mulaw bool) ([]byte, error) {
	inFormat, err := sniffAudioFormat(raw)
	if err != nil {
		return nil, err
	}

	// Формат выбирается по камере: G.711 бывает двух законов, и камера
	// принимает только тот, что объявила в SDP. Отправка «не того»
	// заканчивается тишиной без единой ошибки.
	format := "alaw"
	if mulaw {
		format = "mulaw"
	}

	// Ресемплинг 48 → 8 кГц делает ffmpeg: он уже есть в образе, а
	// фильтр вручную — лишний источник ошибок в звуке. Входной формат
	// задаём явно по сигнатуре: детектор отдаёт OGG, внешний silero —
	// WAV/OGG, остальное не разбираем вовсе.
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-v", "error",
		"-f", inFormat, "-i", "pipe:0",
		"-ar", strconv.Itoa(talkSampleRate), "-ac", "1",
		"-f", format,
		"pipe:1",
	)
	cmd.Stdin = bytes.NewReader(raw)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errBuf.String())
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return nil, fmt.Errorf("перекодировать речь для камеры: %s", detail)
	}
	return out.Bytes(), nil
}

// streamG711 отправляет звук на камеру в темпе реального времени.
//
// Без темпа нельзя: если выдать весь файл разом, буфер камеры
// переполняется — звук либо обрывается, либо приезжает искажённым. Спим
// ровно столько, сколько длится отправленная порция, с поправкой на
// накопленное расхождение.
func streamG711(ctx context.Context, session *Backchannel, audio []byte) error {
	const chunk = 160 // 20 мс при 8 кГц — стандартный кадр RTP для G.711
	start := time.Now()
	sent := 0

	for off := 0; off < len(audio); off += chunk {
		end := off + chunk
		if end > len(audio) {
			end = len(audio)
		}
		if err := session.Write(audio[off:end]); err != nil {
			return fmt.Errorf("передать звук на камеру: %w", err)
		}
		sent += end - off

		// Ждём не «после каждой порции по 20 мс», а до расчётного момента:
		// иначе мелкие задержки планировщика накапливаются, и звук
		// отстаёт от реального времени на секунды.
		due := start.Add(time.Duration(float64(sent) / float64(talkSampleRate) * float64(time.Second)))
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return nil
}

// RenderSpeakText подставляет значения в шаблон фразы.
// Шаблоны нужны сценариям охраны: одну и ту же фразу «Внимание, камера
// {camera}» не надо переписывать для каждой камеры. Неизвестные
// подстановки остаются как есть — так опечатка видна в логе, а не
// превращается в пустоту посреди фразы.
// fallbackPattern ищет подстановки вида {name|гость}.
var fallbackPattern = regexp.MustCompile(`\{([a-z_]+)\|([^}]*)\}`)

func RenderSpeakText(tpl string, vars map[string]string) string {
	// Речь не читает переносы строк и лишние пробелы: склеиваем всё
	// в одну строку, иначе паузы появляются посреди фразы.
	return renderTemplate(tpl, vars, true)
}

// RenderNotifyText подставляет значения в шаблон текста уведомления.
//
// От RenderSpeakText отличается тем, что переносы строк сохраняются:
// сообщение в мессенджере читают глазами, и несколько строк в нём
// нормальны («Кто: …», «Куда: …»), а склеивание в одну строку сделало бы
// текст нечитаемым.
func RenderNotifyText(tpl string, vars map[string]string) string {
	return renderTemplate(tpl, vars, false)
}

// renderTemplate — общая подстановка {name} и {name|запасное} в шаблон.
func renderTemplate(tpl string, vars map[string]string, collapse bool) string {
	if tpl == "" {
		return ""
	}
	out := tpl

	// Подстановка с запасным значением: {name|гость}.
	//
	// Нужна для фраз, где имя обязательно по смыслу: «Добро пожаловать,
	// {name}» без имени превращается в «Добро пожаловать,» — обрыв на
	// середине. Запасное слово делает фразу целой и для незнакомой карты.
	fallback := fallbackPattern.FindAllStringSubmatch(out, -1)
	for _, m := range fallback {
		value := vars[m[1]]
		if strings.TrimSpace(value) == "" {
			value = m[2]
		}
		out = strings.ReplaceAll(out, m[0], value)
	}

	for k, v := range vars {
		if v == "" {
			continue
		}
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	// Пустые подстановки, которые не заменились, убираем: «камера »
	// с висящим предлогом звучит как обрыв.
	for _, k := range []string{"camera", "object", "name", "plate", "time", "detail", "card", "user"} {
		out = strings.ReplaceAll(out, "{"+k+"}", "")
	}
	if collapse {
		out = strings.Join(strings.Fields(out), " ")
	}
	return strings.TrimSpace(out)
}

// TTSVoice — голос для выбора в интерфейсе.
type TTSVoice struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// Gender нужен подсказке в интерфейсе: охранные фразы привычнее
	// звучат мужским голосом, объявления — женским. Пусто — пол голоса
	// не заявлен (в документации модели его нет).
	Gender string `json:"gender"`
	// Lang — язык, для которого голос предназначен. Синтезатор
	// определяет язык по тексту, а не по голосу: голос не того языка
	// получит громкую ошибку, а не чужой акцент.
	Lang string `json:"lang,omitempty"`
}

// TTSVoices — голоса внешнего silero-tts (и они же в детекторе для ru).
//
// Список статический: запрашивать его по сети на каждый чих незачем,
// а расхождение проявится сразу — синтез откажет по неизвестному
// голосу. Русские id — спикеры Silero, остальные — спикеры своих
// моделей контейнера (en — Silero v3_en, ko/zh — Piper).
var TTSVoices = []TTSVoice{
	{Value: "aidar", Label: "Айдар", Gender: "male", Lang: "ru"},
	{Value: "eugene", Label: "Евгений", Gender: "male", Lang: "ru"},
	{Value: "baya", Label: "Бая", Gender: "female", Lang: "ru"},
	{Value: "kseniya", Label: "Ксения", Gender: "female", Lang: "ru"},
	{Value: "xenia", Label: "Ксения (второй)", Gender: "female", Lang: "ru"},
	// random — случайный голос модели того языка, на котором написан
	// текст: Silero его поддерживает, детекторный путь тоже.
	{Value: "random", Label: "Случайный"},
	{Value: "en_0", Label: "en_0 (EN)", Lang: "en"},
	{Value: "en_1", Label: "en_1 (EN)", Lang: "en"},
	{Value: "ko_kss", Label: "KSS (KO)", Lang: "ko"},
	{Value: "zh_huayan", Label: "Huayan (ZH)", Gender: "female", Lang: "zh"},
}

// DefaultTTSVoice — голос, если пользователь не выбрал. Остался как
// справка о дефолте детектора: сервисы озвучки пустой голос больше не
// подменяют им — синтезатор выбирает дефолт языка сам.
const DefaultTTSVoice = "aidar"

// Voices возвращает голоса, доступные ТЕКУЩЕМУ синтезатору.
//
// Внешний silero-tts знает все языки каталога. Детектор — только
// русскую Silero: отдавать его панели английские голоса означало бы
// предлагать оператору заведомо падающий выбор.
func (s *SpeakService) Voices() []TTSVoice {
	if s != nil {
		if _, external := s.tts.(*HTTPTTS); external {
			return TTSVoices
		}
	}
	out := make([]TTSVoice, 0, len(TTSVoices))
	for _, v := range TTSVoices {
		if v.Lang == "ru" || v.Value == "random" {
			out = append(out, v)
		}
	}
	return out
}
