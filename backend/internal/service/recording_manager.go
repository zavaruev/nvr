package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/live"
)

// SavedClip описывает сохранённый клип для записи в таблицу recordings.
type SavedClip struct {
	CameraID  uuid.UUID
	EventTime time.Time
	// StartTime — фактическое начало клипа: он склеен из целых сегментов,
	// поэтому не обязан совпадать с «событие минус пребуфер».
	// Прививка времени к реальному содержимому файла — единственный способ
	// правильно поставить метки детекций на шкале архива.
	StartTime time.Time
	Path      string
	Size      int64
	// DurationSec — измеренная длительность клипа, а не номинальные
	// pre+post: они расходятся тем сильнее, чемреже ключевые кадры у камеры.
	DurationSec int
	Resolution  string
	Codec       string
	// TriggerType — что вызвало запись: object, line, face, plate, always.
	// Нужен для поиска в архиве: по нему видно, почему появилась запись.
	TriggerType domain.TriggerType
	// Triggers — все срабатывания события: человек и его лицо, машина и номер.
	// В записи архива видно, из-за чего клип собран целиком, а не только
	// главную причину.
	Triggers []domain.EventTrigger
	// TriggerDetail — расшифровка: класс объекта, имя человека или номер авто.
	TriggerDetail string
}

// RecordingManager управляет записью видео по настройкам камер.
//
// Режимы (detection_settings.record_mode):
//   - off    — запись выключена;
//   - always — непрерывная запись: клипы формируются по расписанию (по часу);
//   - event  — запись по детекции: клип собирается вокруг события с пребуфером.
type RecordingManager struct {
	settings DetectionSettingsSource
	recorder *RecorderService
	storage  *StorageService
	cameras  CameraStreamSource

	// onSaved вызывается после сохранения клипа — бэкенд пишет запись в БД.
	onSaved func(clip SavedClip)

	mu sync.Mutex
	// Камеры, для которых уже запущена непрерывная сегментная запись
	writing map[string]bool
	// Последнее событие по камере — чтобы не собирать клип на каждую детекцию
	lastEvent map[string]time.Time
	// clipSem ограничивает число одновременных сборок клипов.
	//
	// Сборка клипа с камеры, отдающей HEVC или full-range H.264, требует
	// перекодирования: браузер такой поток не воспроизводит. Один ffmpeg
	// при этом забирает больше шести ядер, а совпавшие события десятка
	// камер поднимали нагрузку настолько, что конвейер переставал
	// успевать. Клип нужен через секунды после события, поэтому очередь
	// здесь безвредна, а всплеск нагрузки — нет.
	clipSem chan struct{}

	// tracks — последние рамки детектора. Нужны, чтобы решить, остался ли
	// объект-триггер в кадре: запись заканчивается по его уходу, а не
	// только по таймеру постбуфера. Может быть nil — тогда работаем по
	// времени, как раньше.
	tracks *live.TrackStore
}

// OnSaved задаёт обработчик сохранённого клипа (запись в таблицу recordings).
func (m *RecordingManager) OnSaved(fn func(clip SavedClip)) {
	m.onSaved = fn
}

// WithTracks подключает хранилище последних рамок детектора.
//
// Без него запись по событию заканчивается по таймеру, и медленно
// проезжающая машина остаётся за кадром обрезки: событие одно, а объект
// в кадре ещё секунды.
func (m *RecordingManager) WithTracks(store *live.TrackStore) *RecordingManager {
	m.tracks = store
	return m
}

// DetectionSettingsSource отдаёт настройки камер.
//
// ListEnabled — камеры с включённой детекцией (для обработки событий),
// ListRecording — камеры с включённой записью. Это разные переключатели:
// камеру без видеоаналитики тоже держат на непрерывной записи.
type DetectionSettingsSource interface {
	ListEnabled(ctx context.Context) ([]domain.DetectionSettings, error)
	ListRecording(ctx context.Context) ([]domain.DetectionSettings, error)
}

// CameraStreamSource отдаёт RTSP-адрес камеры для записи.
type CameraStreamSource interface {
	StreamURLForRecord(ctx context.Context, cameraID uuid.UUID) (string, error)
}

func NewRecordingManager(settings DetectionSettingsSource, recorder *RecorderService,
	storage *StorageService, cameras CameraStreamSource) *RecordingManager {
	return &RecordingManager{
		settings:  settings,
		recorder:  recorder,
		storage:   storage,
		cameras:   cameras,
		writing:   make(map[string]bool),
		lastEvent: make(map[string]time.Time),
		clipSem:   make(chan struct{}, clipMaxConcurrent()),
	}
}

// clipMaxConcurrent возвращает предел одновременных сборок клипов.
//
// По умолчанию две: этого достаточно, чтобы событие обрабатывалось без
// заметной задержки, и мало, чтобы перекодирование не заняло процессор
// целиком. Значение можно поднять переменной окружения на машине с
// большим числом ядер.
func clipMaxConcurrent() int {
	const def = 2
	raw := strings.TrimSpace(os.Getenv("CLIP_MAX_CONCURRENT"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	return n
}

// Sync запускает и останавливает непрерывную запись в соответствии с настройками.
// Вызывается периодически из фонового цикла.
func (m *RecordingManager) Sync(ctx context.Context) {
	configs, err := m.settings.ListRecording(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось получить настройки для записи")
		return
	}

	// Камеры, которым нужна сегментная запись.
	// Режим always — пишем непрерывно. Режим event — тоже держим сегменты,
	// иначе неоткуда взять пребуфер «до события».
	wantWriting := make(map[string]bool)
	for _, cfg := range configs {
		if cfg.RecordMode == "always" || cfg.RecordMode == "event" {
			wantWriting[cfg.CameraID.String()] = true
		}
	}

	m.mu.Lock()
	// Останавливаем запись там, где она больше не нужна.
	// Проверяем фактическое состояние рекордера, а не только свою карту:
	// запись могла быть запущена обработкой события.
	for key := range m.writing {
		if !wantWriting[key] {
			delete(m.writing, key)
			id, err := uuid.Parse(key)
			if err == nil {
				go m.recorder.StopWriting(id)
			}
		}
	}
	m.mu.Unlock()

	// Останавливаем записи, которые ведёт рекордер, но которых нет в настройках
	// (например, камеру выключили или удалили).
	m.stopOrphans(ctx, wantWriting)

	// Запускаем запись для новых камер.
	//
	// Режиму event сегменты нужны постоянно, а не с первого события: запись
	// запускалась только в момент события, и пребуфер «до» ещё не был
	// набран — клип пропускался с сообщением «запись идёт с …». Фоновая
	// сегментная запись в буфер стоит недорого (ffmpeg копирует поток без
	// перекодирования), а клип собирается всегда.
	for _, cfg := range configs {
		if cfg.RecordMode != "always" && cfg.RecordMode != "event" {
			continue
		}
		key := cfg.CameraID.String()

		m.mu.Lock()
		already := m.writing[key]
		m.mu.Unlock()
		if already || m.recorder.IsWriting(cfg.CameraID) {
			m.mu.Lock()
			m.writing[key] = true
			m.mu.Unlock()
			continue
		}

		url, err := m.cameras.StreamURLForRecord(ctx, cfg.CameraID)
		if err != nil || url == "" {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("нет RTSP-адреса для записи")
			continue
		}

		mode := "always"
		if cfg.RecordMode == "event" {
			mode = "event"
		}
		if err := m.recorder.StartWriting(cfg.CameraID, url, mode); err != nil {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Str("mode", mode).Msg("не удалось начать запись")
			continue
		}
		m.mu.Lock()
		m.writing[key] = true
		m.mu.Unlock()
	}
}

// ArchiveContinuous запускает непрерывную запись в архив и отправляет в
// хранилище готовые фрагменты. Вызывается из фонового цикла.
//
// Отдельный проход, а не «пусть ffmpeg сам пишет в архив»: ffmpeg ничего не
// знает ни про хранилище (это может быть S3), ни про таблицу recordings. Он
// умеет только резать поток на файлы — дальше их забирает этот проход.
//
// Раньше непрерывная запись на этом и заканчивалась: сегменты копились в
// буфере и через две минуты удалялись. В архиве не появлялось ни одной
// записи, хотя ffmpeg работал и диск заполнялся.
func (m *RecordingManager) ArchiveContinuous(ctx context.Context) {
	configs, err := m.settings.ListRecording(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось получить настройки непрерывной записи")
		return
	}

	wanted := make(map[string]domain.DetectionSettings)
	for _, cfg := range configs {
		if cfg.RecordMode == "always" {
			wanted[cfg.CameraID.String()] = cfg
		}
	}

	// Останавливаем запись там, где режим сменили или камеру выключили.
	for _, id := range m.recorder.ArchiveStreams() {
		if _, ok := wanted[id.String()]; !ok {
			m.recorder.StopArchive(id)
		}
	}

	for key, cfg := range wanted {
		if !m.recorder.IsArchiving(cfg.CameraID) {
			// Камера не пишется — значит открытого «текущего» фрагмента у неё
			// нет, и всё, что лежит в каталоге архива, это остатки прошлого
			// запуска (обрыв потока, перезапуск бэкенда). Забираем их до
			// старта новой записи, включая самый свежий файл.
			//
			// Без этого получалась вечная петля: после обрыва в каталоге
			// оставался один файл двухдневной давности, проверка «фрагмент не
			// закрывается» ниже принимала его за текущий, через доли секунды
			// после запуска гасила новый ffmpeg, а сам файл так и не забирался.
			// 28.12.2026 так стояли сразу три камеры — «забор», «на гараже» и
			// «кухня»: ffmpeg перезапускался каждые 15 секунд, а в архив не
			// попадало ни одного фрагмента.
			for _, chunk := range m.recorder.TakeAllArchiveChunks(cfg.CameraID) {
				m.saveArchiveChunk(ctx, cfg.CameraID, chunk)
			}

			url, err := m.cameras.StreamURLForRecord(ctx, cfg.CameraID)
			if err != nil || url == "" {
				log.Warn().Err(err).Str("camera_id", key[:8]).
					Msg("нет RTSP-адреса для непрерывной записи")
				continue
			}
			if err := m.recorder.StartArchive(cfg.CameraID, url, m.recorder.ChunkSec); err != nil {
				log.Warn().Err(err).Str("camera_id", key[:8]).
					Msg("не удалось начать непрерывную запись")
				continue
			}
		}

		// ffmpeg жив, а фрагмент не закрывается: сегментация застряла и в
		// архив ничего не попадёт. Причина обычно одна — поток камеры пережил
		// перезапуск посреди фрагмента (смена настроек изображения, обрыв), и
		// после него метки времени пошли в другой шкале: -segment_time считает
		// их и до границы фрагмента не доходит никогда. Замерено 22.12.2026 на
		// камере «забор»: 36 минут записи легли в один фрагмент с метками до
		// 215 секунд, и найти в нём время события было нельзя.
		//
		// Перезапускаем архиватор: закрытый фрагмент заберёт следующий проход,
		// а новый ffmpeg подключается к потоку заново и получает нормальные
		// метки. Запас сверх номинала — две минуты: столько нужно ffmpeg на
		// границе фрагмента и на ключевой кадр.
		limit := time.Duration(m.recorder.ChunkSec+120) * time.Second
		if age, ok := m.recorder.ArchiveChunkAge(cfg.CameraID); ok &&
			age > limit {
			log.Warn().Str("camera_id", key[:8]).Dur("age", age).
				Msg("фрагмент непрерывной записи не закрывается — перезапускаю архиватор")
			m.recorder.StopArchive(cfg.CameraID)
			continue
		}

		for _, chunk := range m.recorder.TakeClosedChunks(cfg.CameraID) {
			m.saveArchiveChunk(ctx, cfg.CameraID, chunk)
		}
	}
}

// FlushArchive отправляет в архив готовые файлы остановленных камер.
//
// Нужен при старте (добрать или отбраковать остатки прошлого запуска) и при
// штатной остановке после StopAll, не запуская заново ffmpeg.
func (m *RecordingManager) FlushArchive(ctx context.Context) {
	if m.recorder == nil || m.recorder.ArchiveDir == "" {
		return
	}
	entries, err := os.ReadDir(m.recorder.ArchiveDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		camID, err := uuid.Parse(entry.Name())
		if err != nil || m.recorder.IsArchiving(camID) {
			continue
		}
		for _, chunk := range m.recorder.TakeAllArchiveChunks(camID) {
			m.saveArchiveChunk(ctx, camID, chunk)
		}
	}
}

// saveArchiveChunk отправляет готовый фрагмент непрерывной записи в архив.
func (m *RecordingManager) saveArchiveChunk(ctx context.Context, cameraID uuid.UUID, path string) {
	key := cameraID.String()
	start := archiveChunkStart(path)

	// Разрешение, кодек и длительность узнаём до сохранения: локальное
	// хранилище переносит файл, и после этого читать его будет нечего.
	resolution, codec, duration := ProbeVideo(path)
	if codec == "" || duration <= 0 {
		// Незакрытый или битый MP4 без moov-атома браузер не проиграет, а
		// подстановка ChunkSec создала бы ложный участок на таймлайне.
		log.Warn().Str("camera_id", key[:8]).Str("chunk", filepath.Base(path)).
			Msg("повреждённый или незакрытый фрагмент непрерывной записи пропущен")
		removeFile(path)
		return
	}
	// Длительность из метаданных верит меткам времени внутри файла, а после
	// перезапуска потока посреди фрагмента они дают скачок: ffprobe отдаёт
	// часы вместо минут, и запись на таймлайне закрывает весь вечер.
	// Верхняя граница — время от начала фрагмента до последней записи в него.
	// Проверено 22.12.2026 («забор»): 36-минутный фрагмент получил 4 часа.
	if info, statErr := os.Stat(path); statErr == nil {
		if limit := info.ModTime().Sub(start).Seconds(); limit > 0 && duration > limit {
			log.Warn().Str("camera_id", key[:8]).Str("chunk", filepath.Base(path)).
				Float64("probe_sec", duration).Float64("limit_sec", limit).
				Msg("длительность фрагмента больше времени записи — беру время по файлу")
			duration = limit
		}
	}

	stored, size, err := m.recorder.SaveRecording(ctx, path)
	if err != nil {
		log.Warn().Err(err).Str("camera_id", key[:8]).Str("chunk", filepath.Base(path)).
			Msg("не удалось сохранить фрагмент непрерывной записи")
		return
	}
	// Для S3 файл остаётся на диске после выгрузки — убираем его сами.
	removeFile(path)

	if m.onSaved != nil {
		m.onSaved(SavedClip{
			CameraID:    cameraID,
			EventTime:   start,
			StartTime:   start,
			Path:        stored,
			Size:        size,
			DurationSec: int(duration + 0.5),
			Resolution:  resolution,
			Codec:       codec,
			TriggerType: domain.TriggerAlways,
		})
	}

	log.Info().Str("camera_id", key[:8]).Str("chunk", filepath.Base(path)).
		Int64("size", size).Msg("фрагмент непрерывной записи сохранён в архив")
}

// archiveChunkStart достаёт время начала фрагмента из его имени.
//
// Имя собирает ffmpeg по шаблону clip_<дата>_<время>.mp4. Если файл успели
// переименовать, берём время изменения — запись с нулевой датой сломала бы
// шкалу времени в архиве.
func archiveChunkStart(path string) time.Time {
	name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "clip_"), ".mp4")
	if parsed, err := time.ParseInLocation("20060102_150405", name, time.Local); err == nil {
		return parsed
	}
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Now()
}

// stopOrphans останавливает записи, для которых больше нет включённых настроек.
func (m *RecordingManager) stopOrphans(ctx context.Context, want map[string]bool) {
	for _, id := range m.recorder.ActiveStreams() {
		if !want[id.String()] {
			m.recorder.StopWriting(id)
		}
	}
}

// HandleEvent обрабатывает событие детекции: для режима event собирает клип
// вокруг момента срабатывания с учётом пребуфера.
//
// triggerType и triggerDetail описывают причину срабатывания — они попадут
// в запись архива, чтобы потом можно было понять, что вызвало запись.
func (m *RecordingManager) HandleEvent(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, triggerType domain.TriggerType, triggerDetail string) {

	m.handleEvent(ctx, cameraID, eventTime,
		singleTrigger(triggerType, triggerDetail), false)
}

// HandleEventTriggers собирает клип по событию с полным списком триггеров.
//
// Событие часто вызвано несколькими срабатываниями (человек, лицо, номер), и
// в журнале записей нужно видеть их все. Главный триггер (первый) по-прежнему
// попадает в trigger_type — его читают уведомления и интеграции.
func (m *RecordingManager) HandleEventTriggers(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, triggers []domain.EventTrigger) {

	m.handleEvent(ctx, cameraID, eventTime, triggers, false)
}

// singleTrigger оборачивает один триггер в массив: у вызывающих мест, где
// причина одна (событие СКУД, ручная запись), список не нужен.
func singleTrigger(t domain.TriggerType, detail string) []domain.EventTrigger {
	if t == "" {
		return nil
	}
	return []domain.EventTrigger{{Type: t, Detail: detail}}
}

// HandleEventPriority собирает клип по событию, которое важнее фоновой
// детекции, и не подавляется её кулдауном.
//
// Проход по карте или взлом двери — единичные события, которые нельзя
// потерять из-за того, что за секунду до этого камера записала проехавшую
// машину. Для них кулдаун не применяется: дубли здесь исключены самой
// природой события, а цена пропуска слишком высока.
func (m *RecordingManager) HandleEventPriority(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, triggerType domain.TriggerType, triggerDetail string) {

	m.handleEvent(ctx, cameraID, eventTime,
		singleTrigger(triggerType, triggerDetail), true)
}

// HandleExternal собирает клип по внешнему сигналу.
//
// Отличие от HandleEvent: пишем независимо от того, включена ли у камеры
// запись по детекции. Сигнал «открылись ворота» сам по себе — повод для
// записи; ждать, что камера в этот момент увидит объект, бессмысленно:
// человек мог пройти вне поля зрения, а событие уже произошло.
//
// Буферы приходят из правила: у ворот нужно видеть машину до открытия,
// а у калитки хватает нескольких секунд.
func (m *RecordingManager) HandleExternal(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, preSec, postSec int, detail string) {

	m.HandleRuleClip(ctx, cameraID, eventTime, preSec, postSec,
		domain.TriggerExternal, detail)
}

// HandleRuleClip собирает клип по решению правила охраны.
//
// Триггер передаётся явно: правило может писать и по детекции (тогда в
// архиве будет object/person), и по внешнему сигналу — сводить их к одному
// типу значило бы соврать в журнале записей.
func (m *RecordingManager) HandleRuleClip(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, preSec, postSec int, trigger domain.TriggerType, detail string) {

	if trigger == "" {
		trigger = domain.TriggerObject
	}
	if preSec <= 0 {
		preSec = 5
	}
	if postSec <= 0 {
		postSec = 30
	}

	key := cameraID.String()
	// started — запись началась прямо сейчас, ради этого сигнала.
	started := false
	if !m.recorder.IsWriting(cameraID) {
		url, err := m.cameras.StreamURLForRecord(ctx, cameraID)
		if err != nil || url == "" {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("нет RTSP для записи по внешнему сигналу")
			return
		}
		if err := m.recorder.StartWriting(cameraID, url, "event"); err != nil {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("не удалось начать запись по внешнему сигналу")
			return
		}
		started = true
	}

	// Свой контекст: сборка клипа продолжается после возврата обработчика.
	saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	triggers := singleTrigger(trigger, detail)
	go func() {
		defer cancel()
		m.clipSem <- struct{}{}
		defer func() { <-m.clipSem }()

		window := eventTime
		// Сегментов ДО события может не хватить: запись могла начаться
		// секунду назад (её запускают и мы, и синхронизация настроек), и
		// сборка падала с «пребуфер не набран» — клипа не было вовсе.
		//
		// Поэтому проверяем, покрывает ли буфер нужное окно, и если нет —
		// ждём недостающее время, после чего снимаем то, что происходит
		// сейчас: сигнал «ворота открылись» длится, а не заканчивается
		// в секунду прихода.
		if oldest, _ := m.recorder.SegmentCoverage(cameraID); !oldest.IsZero() {
			need := eventTime.Add(-time.Duration(preSec) * time.Second)
			if oldest.After(need) {
				wait := oldest.Sub(need) + 2*time.Second
				if wait > 25*time.Second {
					wait = 25 * time.Second
				}
				log.Info().Str("camera_id", key[:8]).Dur("wait", wait).Bool("started", started).
					Msg("клип по сигналу: буфер ещё не покрывает окно, ждём")
				select {
				case <-saveCtx.Done():
					return
				case <-time.After(wait):
				}
				window = time.Now()
			}
		}
		m.collectAndSave(saveCtx, cameraID, window, preSec, postSec, triggers)
	}()
}

func (m *RecordingManager) handleEvent(ctx context.Context, cameraID uuid.UUID, eventTime time.Time, triggers []domain.EventTrigger,
	bypassCooldown bool) {

	cfg, err := m.settingsFor(ctx, cameraID)
	if err != nil || cfg == nil || cfg.RecordMode != "event" {
		return
	}

	key := cameraID.String()
	if !bypassCooldown {
		m.mu.Lock()
		// Одно событие на паузу cooldown — иначе клипы будут дублироваться
		if last, ok := m.lastEvent[key]; ok && time.Since(last) < time.Duration(cfg.CooldownSec)*time.Second {
			m.mu.Unlock()
			return
		}
		m.lastEvent[key] = time.Now()
		m.mu.Unlock()
	} else {
		// Отметку времени всё равно обновляем: следующая детекция объекта
		// должна знать, что запись только что была.
		m.mu.Lock()
		m.lastEvent[key] = time.Now()
		m.mu.Unlock()
	}

	// Для событий нужна активная сегментная запись: без неё нет пребуфера.
	if !m.recorder.IsWriting(cameraID) {
		url, err := m.cameras.StreamURLForRecord(ctx, cameraID)
		if err != nil || url == "" {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("нет RTSP для записи события")
			return
		}
		if err := m.recorder.StartWriting(cameraID, url, "event"); err != nil {
			log.Warn().Err(err).Str("camera_id", key[:8]).Msg("не удалось начать запись события")
			return
		}
	}

	// Контекст берём собственный, а не родительский: сборка клипа продолжается
	// после возврата HandleEvent (ждёт постбуфер) и сохраняет файл в MinIO.
	// С родительским контекстом загрузка обрывалась на середине с
	// «context canceled», и клип терялся.
	saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	go func() {
		defer cancel()
		// Сначала дожидаемся, пока объект-триггер уйдёт из кадра: иначе
		// запись обрывается на середине проезда, и в клипе нет самого
		// главного — как объект покидает сцену.
		post := m.postUntilObjectLeaves(saveCtx, cameraID, eventTime, cfg.PostbufferSec, triggers)
		// Ограничиваем одновременные сборки: перекодирование клипа дорогое,
		// а очередь событий разберётся по мере освобождения мест.
		// Семафор берём после ожидания: держать место в очереди всё время
		// проезда машины значило бы блокировать клипы других камер.
		m.clipSem <- struct{}{}
		defer func() { <-m.clipSem }()
		m.collectAndSave(saveCtx, cameraID, eventTime, cfg.PrebufferSec, post,
			triggers)
	}()
}

// Пределы продления записи по присутствию объекта.
const (
	// Свежесть рамок: если детектор не присылал кадров дольше, считать,
	// что «объект в кадре» нельзя: это остаток прошлого кадра.
	trackFreshness = 3 * time.Second

	// Шаг проверки. Секунда — компромисс между точностью момента выхода и
	// числом обращений к памяти.
	visibilityStep = time.Second

	// Максимальная длительность клипа, сек. Буфер сегментов хранится 120
	// секунд (RecorderService.RetainSec), поэтому клип длиннее просто не
	// собрать: его начало уже удалено.
	maxClipSec = 90
)

// postUntilObjectLeaves возвращает постбуфер с учётом присутствия объекта.
//
// Зачем не только время: событие создаётся в момент появления объекта,
// а машина может ехать медленно. Постбуфер в 10 секунд обрывал запись,
// когда машина была ещё в кадре.
//
// Работает по последним рамкам детектора: пока в кадре есть объект того
// же класса, что вызвал событие, запись не заканчивается. Если рамок нет
// (камера без детектора или поток треков не идёт), поведение прежнее —
// ждём ровно постбуфер.
func (m *RecordingManager) postUntilObjectLeaves(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, basePost int, triggers []domain.EventTrigger) int {

	base := basePost
	if base < 0 {
		base = 0
	}
	if m.tracks == nil {
		waitUntil(ctx, eventTime.Add(time.Duration(base)*time.Second))
		return base
	}

	classes := triggerClasses(triggers)
	deadline := eventTime.Add(time.Duration(base) * time.Second)
	// Предел — самый длинный клип, который ещё можно склеить.
	limit := eventTime.Add(maxClipSec * time.Second)

	for {
		now := time.Now()
		if now.After(limit) {
			break
		}
		if now.Before(deadline) {
			waitUntil(ctx, earlier(deadline, now.Add(visibilityStep)))
			if ctx.Err() != nil {
				break
			}
			continue
		}

		// Время постбуфера истекло — продлеваем, только если объект в кадре.
		if !m.objectInFrame(cameraID, classes) {
			break
		}
		deadline = now.Add(visibilityStep)
	}

	post := int(time.Since(eventTime).Seconds()) + 1
	if post < base {
		post = base
	}
	if eventTime.Add(time.Duration(post) * time.Second).After(limit) {
		post = maxClipSec
	}
	if post > base {
		// Пишем, чтобы при разборе «клип всё равно короткий» было видно:
		// продление работало и упёрлось в предел буфера.
		log.Info().Str("camera_id", cameraID.String()[:8]).
			Int("base_sec", base).Int("post_sec", post).
			Msg("запись по событию продлена: объект оставался в кадре")
	}
	return post
}

// objectInFrame проверяет, есть ли в последних рамках объект нужного класса.
//
// Пустой список классов означает «любой объект»: класс триггера не всегда
// известен (например, событие пришло от самой камеры).
func (m *RecordingManager) objectInFrame(cameraID uuid.UUID, classes map[string]bool) bool {
	snapshot, ok := m.tracks.Get(cameraID.String())
	if !ok {
		return false
	}
	if time.Since(snapshot.Time) > trackFreshness {
		return false
	}
	for _, box := range snapshot.Boxes {
		if len(classes) == 0 || classes[strings.ToLower(box.Class)] {
			return true
		}
	}
	return false
}

// triggerClasses собирает классы объектов из триггеров события.
//
// Тип object хранит класс в Detail (car, person), номер и лицо — свои типы:
// для них в кадре достаточно любого человека или машины соответственно.
func triggerClasses(triggers []domain.EventTrigger) map[string]bool {
	out := make(map[string]bool, len(triggers))
	for _, t := range triggers {
		switch t.Type {
		case domain.TriggerObject:
			if t.Detail != "" {
				out[strings.ToLower(t.Detail)] = true
			}
		case domain.TriggerPlate:
			out["car"] = true
		case domain.TriggerFace:
			out["person"] = true
		}
	}
	return out
}

// waitUntil ждёт до указанного момента или до отмены контекста.
func waitUntil(ctx context.Context, at time.Time) {
	d := time.Until(at)
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// earlier возвращает более ранний момент из двух.
func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Выполняется в отдельной горутине: сборка занимает время ожидания постбуфера.
func (m *RecordingManager) collectAndSave(ctx context.Context, cameraID uuid.UUID,
	eventTime time.Time, pre, post int, triggers []domain.EventTrigger) {

	// Разбор для логов: причина одна, даже если срабатываний было несколько.
	triggerType, triggerDetail := domain.TriggerType(""), ""
	if len(triggers) > 0 {
		triggerType, triggerDetail = triggers[0].Type, triggers[0].Detail
	}

	clip, startTime, clipDuration, err := m.recorder.CollectClip(cameraID, eventTime, pre, post)
	if err != nil {
		// Отдельно выделяем нехватку пребуфера: это не сбой, а ожидаемое
		// следствие того, что запись началась позже события. Оператору
		// полезно знать, что клипа нет именно поэтому.
		if strings.Contains(err.Error(), "пребуфер не набран") {
			log.Info().Str("camera_id", cameraID.String()[:8]).
				Str("trigger", triggerDetail).
				Msgf("клип пропущен: %v — увеличьте пребуфер в настройках камеры", err)
			return
		}
		log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).Msg("не удалось собрать клип")
		return
	}
	if clip == "" {
		log.Debug().Str("camera_id", cameraID.String()[:8]).
			Msg("нет сегментов для клипа — запись только началась")
		return
	}

	stored, size, err := m.recorder.SaveRecording(ctx, clip)
	if err != nil {
		log.Warn().Err(err).Str("camera_id", cameraID.String()[:8]).Msg("не удалось сохранить клип")
		return
	}
	// Разрешение, кодек и длительность определяем до удаления буферного файла.
	resolution, codec, probedDuration := ProbeVideo(clip)
	if probedDuration > 0 {
		clipDuration = probedDuration
	}
	if clipDuration <= 0 {
		clipDuration = float64(pre + post)
	}
	if startTime.IsZero() {
		// Время начала сегмента не разобралось — лучше отступить от события
		// на половину клипа, чем записать нулевую дату.
		startTime = eventTime.Add(-time.Duration(clipDuration/2) * time.Second)
	}
	// Буферный файл больше не нужен — данные уже в хранилище
	removeFile(clip)

	if m.onSaved != nil {
		m.onSaved(SavedClip{
			CameraID:      cameraID,
			EventTime:     eventTime,
			StartTime:     startTime,
			Path:          stored,
			Size:          size,
			DurationSec:   int(clipDuration + 0.5),
			Resolution:    resolution,
			Codec:         codec,
			TriggerType:   triggerType,
			TriggerDetail: triggerDetail,
			Triggers:      triggers,
		})
	}
	log.Info().
		Str("camera_id", cameraID.String()[:8]).
		Int64("size", size).
		Msg("видео события сохранено")
}

// removeFile удаляет временный файл, ошибку только логируем.
func removeFile(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Debug().Err(err).Str("path", path).Msg("не удалось удалить временный файл")
	}
}

// settingsFor возвращает настройки одной камеры.
// SettingsFor возвращает настройки детекции камеры.
//
// Нужно снаружи: съёмка по событию доступа использует пребуфер, чтобы
// понять, сколько ждать наполнения буфера сегментов перед сборкой клипа.
func (m *RecordingManager) SettingsFor(ctx context.Context, cameraID uuid.UUID) (*domain.DetectionSettings, error) {
	return m.settingsFor(ctx, cameraID)
}

func (m *RecordingManager) settingsFor(ctx context.Context, cameraID uuid.UUID) (*domain.DetectionSettings, error) {
	configs, err := m.settings.ListEnabled(ctx)
	if err != nil {
		return nil, err
	}
	for i := range configs {
		if configs[i].CameraID == cameraID {
			return &configs[i], nil
		}
	}
	return nil, nil
}
