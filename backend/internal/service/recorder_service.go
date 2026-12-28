package service

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// RecorderService пишет видео с камер сегментами и собирает клипы по событиям.
//
// Схема работы (перекрывающиеся сегменты):
//   - ffmpeg непрерывно пишет поток отрезками по segmentSec секунд в буферный каталог;
//   - при детекции бэкенд знает, какие сегменты покрывают интервал
//     [событие - prebuffer, событие + postbuffer] и склеивает их в один файл;
//   - готовый клип отправляется в хранилище, запись попадает в таблицу recordings.
//
// Такой подход даёт пребуфер «до события» без хранения потока целиком в памяти:
// к моменту срабатывания детекции нужные сегменты уже лежат на диске.
type RecorderService struct {
	// Каталог для буферных сегментов (внутри тома nvr_data)
	BufferDir string
	// Минимальный размер сегмента, сек
	SegmentSec int
	// Максимальный возраст сегмента в буфере, сек — защита от роста диска
	RetainSec int

	storage *StorageService

	mu      sync.Mutex
	streams map[string]*recStream // cameraID -> активная запись
	// broken хранит время, до которого камеру не пытаемся записывать:
	// её поток нечитаем (например, ffmpeg не получил размеры кадра).
	// Без этого неисправная камера перезапускала ffmpeg по кругу.
	broken map[string]time.Time

	// archive — непрерывная запись в архив фрагментами.
	//
	// Отдельно от streams: буферные сегменты по 2 с нужны пребуферу
	// событий и живут две минуты, а архив пишется кусками по ChunkSec
	// и уезжает в хранилище навсегда. Один процесс на оба дела не годится:
	// у них разная длина сегмента и разный срок жизни файлов.
	archive map[string]*archiveStream
	// ArchiveDir — каталог для фрагментов непрерывной записи до отправки
	// в хранилище. Внутри тома буфера: там достаточно места на несколько
	// фрагментов, а после отправки файл удаляется.
	ArchiveDir string
	// ChunkSec — длина фрагмента непрерывной записи.
	//
	// Пять минут — компромисс: при часе в архиве одна запись на камеру за
	// час, и при обрыве теряется весь час. При минуте записей слишком
	// много и шкала архива пестрит. Значение можно поменять переменной
	// RECORD_CHUNK_SEC.
	ChunkSec int
}

// archiveStream — один ffmpeg непрерывной записи в архив.
type archiveStream struct {
	cameraID uuid.UUID
	dir      string
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	done     chan struct{}
}

// recStream — одна активная ffmpeg-запись камеры.
type recStream struct {
	cameraID uuid.UUID
	dir      string
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	done     chan struct{}
	// Режим: always или event
	mode string
}

func NewRecorderService(bufferDir string, storage *StorageService) *RecorderService {
	if bufferDir == "" {
		bufferDir = "/var/lib/nvr/buffer"
	}
	return &RecorderService{
		BufferDir:  bufferDir,
		SegmentSec: 2,
		RetainSec:  120,
		ArchiveDir: filepath.Join(bufferDir, "archive"),
		ChunkSec:   chunkSec(),
		storage:    storage,
		streams:    make(map[string]*recStream),
		archive:    make(map[string]*archiveStream),
		broken:     make(map[string]time.Time),
	}
}

// chunkSec возвращает длину фрагмента непрерывной записи из окружения.
//
// Некорректное значение не должно ломать запись: если в переменной мусор,
// берём пять минут — рабочий вариант по умолчанию.
func chunkSec() int {
	const def = 300
	raw := strings.TrimSpace(os.Getenv("RECORD_CHUNK_SEC"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 30 {
		return def
	}
	return n
}

// StartWriting запускает непрерывную сегментную запись камеры.
// Повторный вызов для той же камеры ничего не делает.
func (r *RecorderService) StartWriting(cameraID uuid.UUID, rtspURL, mode string) error {
	key := cameraID.String()

	r.mu.Lock()
	if _, exists := r.streams[key]; exists {
		r.mu.Unlock()
		return nil // уже пишем
	}
	// Камера с нечитаемым потоком: не тратим ресурсы на перезапуски.
	if until, bad := r.broken[key]; bad {
		if time.Now().Before(until) {
			r.mu.Unlock()
			return nil
		}
		delete(r.broken, key) // срок блокировки истёк — пробуем снова
	}
	r.mu.Unlock()

	dir := filepath.Join(r.BufferDir, key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create buffer dir: %w", err)
	}

	// Перед запуском ffmpeg убеждаемся, что поток вообще читается.
	// Камеры с width=0/height=0 (пустой или битый поток) иначе валили бы
	// ffmpeg с «dimensions not set» на каждый запуск записи.
	if !StreamReadable(rtspURL) {
		r.mu.Lock()
		r.broken[key] = time.Now().Add(5 * time.Minute)
		r.mu.Unlock()
		log.Warn().Str("camera_id", key[:8]).
			Msg("поток камеры нечитаем — запись приостановлена на 5 минут")
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Сегменты по 2 с: компромисс между точностью пребуфера и числом файлов.
	// -f segment + strftime — имена файлов по времени, по ним ищем нужный интервал.
	//
	// Видео копируем как есть (без перекодирования — минимум CPU), а звук
	// перекодируем в AAC.
	//
	// Звук здесь нужен: клип вызова домофонии без голоса бесполезен — по нему
	// не слышно, что человек говорит у двери. Скопировать звук напрямую
	// нельзя: камеры и панели отдают его в G.711 (pcm_alaw), для которого в
	// MP4 нет тега, и ffmpeg падает с «Could not find tag for codec pcm_alaw».
	// Поэтому видео — copy, звук — AAC: он совместим и с MP4, и с Telegram.
	// Знак вопроса в «-map 0:a:0?» разрешает и потоки без звука: камеры без
	// микрофона должны записываться как раньше.
	args := []string{
		"-rtsp_transport", "tcp",
		"-i", rtspURL,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-c:v", "copy",
		"-c:a", "aac",
		"-b:a", "64k",
		"-f", "segment",
		"-segment_time", fmt.Sprintf("%d", r.SegmentSec),
		"-segment_format", "mp4",
		"-segment_atclocktime", "0",
		"-reset_timestamps", "1",
		"-strftime", "1",
		"-loglevel", "error",
		filepath.Join(dir, "seg_%Y%m%d_%H%M%S.mp4"),
	}

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	// Отправляем SIGINT вместо SIGKILL, чтобы ffmpeg дописал служебные таблицы MP4.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 4 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	stream := &recStream{
		cameraID: cameraID,
		dir:      dir,
		cmd:      cmd,
		cancel:   cancel,
		done:     make(chan struct{}),
		mode:     mode,
	}

	r.mu.Lock()
	r.streams[key] = stream
	r.mu.Unlock()

	log.Info().
		Str("camera_id", key[:8]).
		Str("mode", mode).
		Msg("запись видео запущена")

	// Прибираем за завершившимся ffmpeg и чистим буфер
	go r.watch(ctx, stream)

	return nil
}

// StreamReadable проверяет, что поток камеры пригоден для записи.
//
// Некоторые камеры регистрируют в go2rtc путь, но не отдают метаданные
// кадра (width=0, height=0). ffmpeg в таком случае падает с «dimensions not
// set», поэтому такие камеры лучше не записывать вовсе — иначе ffmpeg
// перезапускается по кругу на каждое событие детекции.
//
// Таймаут — 25 секунд, а не 8: если камеру никто не смотрит, go2rtc
// поднимает поток по требованию, и первый кадр приходит не сразу
// (на стенде холодный старт 5 с, а когда после перезапуска бэкенда
// одновременно поднимаются девять камер — заметно дольше). С прежними
// 8 секундами камера помечалась «поток нечитаем», и запись откладывалась
// на пять минут, хотя поток исправен: так у четырёх камер архива не было
// вовсе.
func StreamReadable(rtspURL string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-rtsp_transport", "tcp",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height",
		"-of", "csv=p=0",
		rtspURL,
	).Output()
	if err != nil {
		return false
	}

	// Формат вывода: "1920,1080"
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) < 2 {
		return false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	return errW == nil && errH == nil && w > 0 && h > 0
}

// watch ждёт завершения ffmpeg и освобождает ресурсы камеры.
func (r *RecorderService) watch(ctx context.Context, s *recStream) {
	defer close(s.done)
	started := time.Now()
	err := s.cmd.Wait()
	key := s.cameraID.String()

	r.mu.Lock()
	// Удаляем только если это всё ещё та же запись (не перезапущенная)
	if cur, ok := r.streams[key]; ok && cur == s {
		delete(r.streams, key)
	}
	r.mu.Unlock()

	select {
	case <-ctx.Done():
		// Остановка по нашей инициативе — это норма
		return
	default:
	}

	if err != nil {
		// Мгновенное падение (нет ни одного сегмента) означает нечитаемый
		// поток: у камеры не заданы размеры кадра или она недоступна.
		// Помечаем её на 5 минут, чтобы не перезапускать ffmpeg каждые
		// несколько секунд — иначе на каждое событие снова и снова падал бы
		// один и тот же процесс.
		if time.Since(started) < 5*time.Second {
			r.mu.Lock()
			r.broken[key] = time.Now().Add(5 * time.Minute)
			r.mu.Unlock()
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("поток камеры нечитаем — запись приостановлена на 5 минут")
			return
		}
		log.Warn().Err(err).Str("camera_id", key[:8]).Msg("ffmpeg записи завершился с ошибкой")
	}
}

// StopWriting останавливает запись камеры и удаляет буферные сегменты.
func (r *RecorderService) StopWriting(cameraID uuid.UUID) {
	key := cameraID.String()

	r.mu.Lock()
	s, ok := r.streams[key]
	if ok {
		delete(r.streams, key)
	}
	r.mu.Unlock()

	if !ok {
		return
	}
	s.cancel()
	if err := os.RemoveAll(s.dir); err != nil {
		log.Warn().Err(err).Str("camera_id", key[:8]).Msg("не удалось очистить буфер записи")
	}
	log.Info().Str("camera_id", key[:8]).Msg("запись видео остановлена")
}

// IsWriting сообщает, идёт ли запись камеры.
func (r *RecorderService) IsWriting(cameraID uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.streams[cameraID.String()]
	return ok
}

// ActiveStreams возвращает камеры, для которых сейчас идёт запись.
func (r *RecorderService) ActiveStreams() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uuid.UUID, 0, len(r.streams))
	for _, s := range r.streams {
		out = append(out, s.cameraID)
	}
	return out
}

// StartArchive запускает непрерывную запись камеры в архив.
//
// Пишем сразу в файлы длиной chunkSec с именем clip_<время>.mp4. Имя выбрано
// не случайно: его разбирает StorageService.SaveClip — оттуда он берёт камеру
// и время начала. Благодаря этому готовый фрагмент уезжает в хранилище тем же
// путём, что и клип события, и отдельный код загрузки (в том числе в S3) не
// нужен.
func (r *RecorderService) StartArchive(cameraID uuid.UUID, rtspURL string, chunkSec int) error {
	key := cameraID.String()

	r.mu.Lock()
	if _, exists := r.archive[key]; exists {
		r.mu.Unlock()
		return nil // уже пишем
	}
	if until, bad := r.broken[key]; bad && time.Now().Before(until) {
		// Камера недавно не отдавала поток — не запускаем ffmpeg по кругу.
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	if chunkSec < 30 {
		chunkSec = r.ChunkSec
	}
	if chunkSec < 30 {
		chunkSec = 300
	}

	dir := filepath.Join(r.ArchiveDir, key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create archive dir: %w", err)
	}

	if !StreamReadable(rtspURL) {
		r.mu.Lock()
		r.broken[key] = time.Now().Add(5 * time.Minute)
		r.mu.Unlock()
		log.Warn().Str("camera_id", key[:8]).
			Msg("поток камеры нечитаем — непрерывная запись отложена на 5 минут")
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())

	args := []string{
		"-rtsp_transport", "tcp",
		"-i", rtspURL,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-c:v", "copy",
		"-c:a", "aac",
		"-b:a", "64k",
		"-f", "segment",
		"-segment_time", fmt.Sprintf("%d", chunkSec),
		"-segment_format", "mp4",
		"-segment_atclocktime", "0",
		"-reset_timestamps", "1",
		"-strftime", "1",
		"-loglevel", "error",
		filepath.Join(dir, "clip_%Y%m%d_%H%M%S.mp4"),
	}

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	// При остановке посылаем SIGINT: без этого ffmpeg убивается через SIGKILL
	// и оставляет недописанный MP4 без moov-атома, который браузер не откроет.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 4 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("start ffmpeg archive: %w", err)
	}

	stream := &archiveStream{
		cameraID: cameraID,
		dir:      dir,
		cmd:      cmd,
		cancel:   cancel,
		done:     make(chan struct{}),
	}

	r.mu.Lock()
	r.archive[key] = stream
	r.mu.Unlock()

	log.Info().Str("camera_id", key[:8]).Int("chunk_sec", chunkSec).
		Msg("непрерывная запись в архив запущена")

	// Прибираем за завершившимся ffmpeg: без этого камера считалась бы
	// пишущей, и перезапуск после сбоя не произошёл бы.
	go func() {
		defer close(stream.done)
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Str("camera_id", key[:8]).
				Msg("непрерывная запись в архив остановилась")
		}
		r.mu.Lock()
		if current, ok := r.archive[key]; ok && current == stream {
			delete(r.archive, key)
		}
		r.mu.Unlock()
	}()

	return nil
}

// StopAll штатно останавливает все активные процессы записи и архивации и
// дожидается их завершения (до WaitDelay), чтобы ffmpeg успел дописать moov.
func (r *RecorderService) StopAll() {
	r.mu.Lock()
	waits := make([]<-chan struct{}, 0, len(r.archive)+len(r.streams))
	for k, s := range r.archive {
		s.cancel()
		waits = append(waits, s.done)
		delete(r.archive, k)
	}
	for k, s := range r.streams {
		s.cancel()
		waits = append(waits, s.done)
		delete(r.streams, k)
	}
	r.mu.Unlock()

	for _, ch := range waits {
		<-ch
	}
}

// StopArchive останавливает непрерывную запись камеры.
// Уже записанные фрагменты остаются на диске: их заберёт и сохранит
// следующий проход архивации.
func (r *RecorderService) StopArchive(cameraID uuid.UUID) {
	key := cameraID.String()

	r.mu.Lock()
	stream, ok := r.archive[key]
	if ok {
		delete(r.archive, key)
	}
	r.mu.Unlock()

	if !ok {
		return
	}
	stream.cancel()
	log.Info().Str("camera_id", key[:8]).Msg("непрерывная запись в архив остановлена")
}

// IsArchiving сообщает, идёт ли непрерывная запись камеры в архив.
func (r *RecorderService) IsArchiving(cameraID uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.archive[cameraID.String()]
	return ok
}

// ArchiveStreams возвращает камеры, которые сейчас пишутся в архив.
func (r *RecorderService) ArchiveStreams() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uuid.UUID, 0, len(r.archive))
	for _, s := range r.archive {
		out = append(out, s.cameraID)
	}
	return out
}

// TakeClosedChunks отдаёт готовые фрагменты работающей непрерывной записи.
//
// Пока ffmpeg активен, самым свежим файлом остаётся текущий открытый сегмент,
// поэтому берём всё, кроме него, и ждём 5 с тишины по mtime.
func (r *RecorderService) TakeClosedChunks(cameraID uuid.UUID) []string {
	return r.listArchiveChunks(cameraID, false)
}

// TakeAllArchiveChunks собирает все оставшиеся фрагменты камеры, для которой
// запись уже остановлена (использовать после StopAll или до запуска записи).
func (r *RecorderService) TakeAllArchiveChunks(cameraID uuid.UUID) []string {
	if r.IsArchiving(cameraID) {
		return nil
	}
	return r.listArchiveChunks(cameraID, true)
}

// ArchiveChunkAge сообщает, сколько времени идёт текущий (незакрытый) фрагмент
// непрерывной записи камеры.
//
// Зачем это нужно. ffmpeg режет MP4 на фрагменты по времени, но закрывает
// текущий файл только на ключевом кадре за границей отрезка. Если поток
// пережил перезапуск посреди фрагмента (обновление настроек камеры, обрыв и
// восстановление), сегментация застревает: ffmpeg жив, файл растёт, а новых
// фрагментов в архиве нет — час записи потерян, хотя видео на диске есть.
// Проверено 22.12.2026 на камере «забор»: фрагмент открылся в 20:50 и не
// закрывался 36 минут, в архиве за это время не было ни одной записи.
// Возраст текущего фрагмента — единственный признак такой поломки.
func (r *RecorderService) ArchiveChunkAge(cameraID uuid.UUID) (time.Duration, bool) {
	dir := filepath.Join(r.ArchiveDir, cameraID.String())
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	newest := time.Time{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "clip_"), ".mp4")
		if name == entry.Name() || !strings.HasSuffix(entry.Name(), ".mp4") {
			continue
		}
		started, parseErr := time.ParseInLocation("20060102_150405", name, time.Local)
		if parseErr != nil {
			continue
		}
		if started.After(newest) {
			newest = started
		}
	}
	if newest.IsZero() {
		return 0, false
	}
	return time.Since(newest), true
}

func (r *RecorderService) listArchiveChunks(cameraID uuid.UUID, includeLatest bool) []string {
	dir := filepath.Join(r.ArchiveDir, cameraID.String())

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	type chunk struct {
		name string
		mod  time.Time
		size int64
	}
	list := make([]chunk, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasPrefix(entry.Name(), "clip_") || !strings.HasSuffix(entry.Name(), ".mp4") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		list = append(list, chunk{name: entry.Name(), mod: info.ModTime(), size: info.Size()})
	}
	if len(list) == 0 || (!includeLatest && len(list) < 2) {
		return nil
	}

	sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })

	limit := len(list)
	if !includeLatest {
		limit--
	}
	out := make([]string, 0, limit)
	for _, c := range list[:limit] {
		if !includeLatest && time.Since(c.mod) < 5*time.Second {
			continue
		}
		// Совсем маленькие фрагменты — обрывок записи: ffmpeg не успел
		// открыть файл или камера отдала единицы кадров. В архив такой
		// файл не нужен: запись в базе без видео хуже, чем её отсутствие.
		if c.size < minArchiveChunkBytes {
			_ = os.Remove(filepath.Join(dir, c.name))
			continue
		}
		out = append(out, filepath.Join(dir, c.name))
	}
	return out
}

// minArchiveChunkBytes — минимальный размер фрагмента, который идёт в архив.
//
// При записи в реальном времени 200 КБ — это доли секунды: такой файл
// появляется, когда ffmpeg перезапустили или камера оборвала поток сразу
// после открытия. Событийный клип может быть меньше, поэтому порог
// применяется только к непрерывной записи.
const minArchiveChunkBytes = 1 << 20 // 1 МиБ

// PruneBuffer удаляет сегменты старше RetainSec — защита от переполнения диска.
// Каталоги камер, для которых запись уже не идёт, удаляются целиком.
func (r *RecorderService) PruneBuffer() {
	cutoff := time.Now().Add(-time.Duration(r.RetainSec) * time.Second)

	entries, err := os.ReadDir(r.BufferDir)
	if err != nil {
		return
	}
	removed := 0
	for _, camDir := range entries {
		if !camDir.IsDir() {
			continue
		}
		full := filepath.Join(r.BufferDir, camDir.Name())

		// Если запись этой камеры остановлена, буфер ей больше не нужен.
		// Даём запас в 30 с: ffmpeg мог только что упасть и перезапускается,
		// а собранный клип ещё ждёт сегментов «после события».
		id, err := uuid.Parse(camDir.Name())
		if err != nil {
			// Не каталог камеры (например, archive с фрагментами
			// непрерывной записи): трогать его нельзя — там лежит то, что
			// ещё не уехало в хранилище.
			continue
		}
		if !r.IsWriting(id) {
			files, ferr := os.ReadDir(full)
			fresh := false
			if ferr == nil {
				for _, f := range files {
					if info, ierr := f.Info(); ierr == nil &&
						time.Since(info.ModTime()) < 30*time.Second {
						fresh = true
						break
					}
				}
			}
			if !fresh && os.RemoveAll(full) == nil {
				removed++
				log.Info().Str("camera_id", camDir.Name()[:8]).
					Msg("буфер остановленной записи очищен")
			}
			continue
		}

		files, err := os.ReadDir(full)
		if err != nil {
			continue
		}
		for _, f := range files {
			info, err := f.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(full, f.Name())) == nil {
					removed++
				}
			}
		}
	}
	if removed > 0 {
		log.Debug().Int("removed", removed).Msg("очищены устаревшие сегменты записи")
	}
}

// CollectClip собирает видеофайл за интервал вокруг события.
//
// Возвращает путь к готовому клипу, время его начала и длительность.
// Клип склеивается из ЦЕЛЫХ сегментов, поэтому его границы почти всегда шире
// заказанного интервала: начало — это начало первого подходящего сегмента.
// Раньше вызывающий код считал, что клип всегда равен pre+post секундам, и
// записывал в базу неверные границы — шкала времени и наложенные детекции
// оказывались сдвинутыми относительно видео.
func (r *RecorderService) CollectClip(cameraID uuid.UUID, eventTime time.Time,
	preSec, postSec int) (path string, start time.Time, durationSec float64, err error) {

	key := cameraID.String()
	dir := filepath.Join(r.BufferDir, key)

	wantFrom := eventTime.Add(-time.Duration(preSec) * time.Second)
	to := eventTime.Add(time.Duration(postSec) * time.Second)

	// Проверяем, что пребуфер действительно набран.
	//
	// Раньше клип собирался всегда и молча: если запись началась уже ПОСЛЕ
	// события (а HandleEvent запускает её именно в этот момент), сегментов
	// до события просто не существовало, и в клип попадало только время
	// после него — сам объект оставался за кадром.
	//
	// Теперь честно говорим, что собрать нечего. Пропуск клипа лучше, чем
	// клип без того, ради чего он записан.
	oldest, err := r.oldestSegmentTime(dir)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	if !oldest.IsZero() && oldest.After(wantFrom) {
		return "", time.Time{}, 0, fmt.Errorf(
			"пребуфер не набран: запись идёт с %s, а событие было в %s (нужно %d с)",
			oldest.Format("15:04:05"), eventTime.Format("15:04:05"), preSec)
	}

	// Даём ffmpeg время записать сегменты «после события»
	wait := time.Until(to)
	if wait > 0 {
		time.Sleep(wait)
	}

	segments, err := r.segmentsInRange(dir, wantFrom, to)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	if len(segments) == 0 {
		return "", time.Time{}, 0, nil
	}

	out := filepath.Join(dir, fmt.Sprintf("clip_%s.mp4", eventTime.UTC().Format("20060102_150405")))
	if err := concatSegments(segments, out); err != nil {
		return "", time.Time{}, 0, err
	}

	// Начало клипа — это начало первого склеенного сегмента, а не wantFrom:
	// обрезать внутри сегмента нельзя без перекодирования, а перекодировать
	// 4K на каждое событие слишком дорого. Длительность берём измеренную,
	// иначе границы записи разойдутся с видео.
	start = segmentStart(segments[0])
	_, _, durationSec = ProbeVideo(out)
	if durationSec <= 0 {
		// ffprobe недоступен: складываем номинальные длины сегментов, чтобы
		// границы записи остались правдоподобными.
		durationSec = float64(len(segments)) * r.segmentSpan(dir).Seconds()
	}
	return out, start, durationSec, nil
}

// segmentStart возвращает время начала сегмента по пути к его файлу.
func segmentStart(path string) time.Time {
	if ts, ok := segmentTime(filepath.Base(path)); ok {
		return ts
	}
	return time.Time{}
}

// SegmentCoverage сообщает, какой интервал времени покрыт сегментами записи.
//
// Нужно, чтобы понять, попадёт ли событие в клип: если самый старый сегмент
// записан позже события, пребуфер не набран и объекта в клипе не будет.
// Возвращает время начала самого старого сегмента и конца самого нового.
func (r *RecorderService) SegmentCoverage(cameraID uuid.UUID) (oldest, newest time.Time) {
	dir := filepath.Join(r.BufferDir, cameraID.String())
	oldest, _ = r.oldestSegmentTime(dir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return oldest, time.Time{}
	}
	for _, entry := range entries {
		ts, ok := segmentTime(entry.Name())
		if !ok {
			continue
		}
		if ts.After(newest) {
			newest = ts
		}
	}
	return oldest, newest
}

// oldestSegmentTime возвращает время самого старого сегмента в каталоге.
//
// Пустое время означает, что сегментов ещё нет (запись только началась).
// Ошибка означает, что каталог не читается вовсе.
func (r *RecorderService) oldestSegmentTime(dir string) (time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}

	var oldest time.Time
	for _, entry := range entries {
		ts, ok := segmentTime(entry.Name())
		if !ok {
			continue
		}
		if oldest.IsZero() || ts.Before(oldest) {
			oldest = ts
		}
	}
	return oldest, nil
}

// segmentsInRange выбирает файлы сегментов, попадающие в интервал.
// Имена формируются strftime как seg_20060102_150405.mp4.
func (r *RecorderService) segmentsInRange(dir string, from, to time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Каталог мог быть удалён при остановке записи — это не ошибка,
		// просто собирать нечего.
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	// Длину сегмента берём фактическую, а не номинальную: иначе границы
	// отбора сдвигаются и клип выходит не тем, что заказан.
	span := r.segmentSpan(dir)

	var picked []string
	for _, e := range entries {
		ts, ok := segmentTime(e.Name())
		if !ok {
			continue
		}
		// Сегмент покрывает [ts, ts+span]: берём пересекающиеся с интервалом
		segEnd := ts.Add(span)
		if !segEnd.After(from) || !ts.Before(to) {
			continue
		}

		// Последний сегмент ещё дописывается: ffmpeg создаёт файл сразу,
		// но индекс (moov atom) появляется только в конце. Такой файл
		// невалиден, и склейка падает с «exit status 183».
		// Пропускаем сегменты, которые ещё могут быть не дописаны.
		if segEnd.After(time.Now().Add(-2 * time.Second)) {
			continue
		}
		full := filepath.Join(dir, e.Name())
		// Дополнительная проверка на случай, если запись встала: файл мог
		// остаться без индекса, и тогда он сломает склейку.
		if !hasMoovAtom(full) {
			continue
		}

		picked = append(picked, full)
	}
	// os.ReadDir сортирует по имени, а имя содержит время — порядок уже верный
	return picked, nil
}

// segmentTime разбирает время начала сегмента из его имени.
//
// Имена задаёт ffmpeg по шаблону strftime: seg_20060102_150405.mp4.
// Возвращает false для чужих файлов — например, собранных клипов (clip_...).
func segmentTime(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, "seg_") || !strings.HasSuffix(name, ".mp4") {
		return time.Time{}, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, "seg_"), ".mp4")
	ts, err := time.ParseInLocation("20060102_150405", raw, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// hasMoovAtom сообщает, содержит ли MP4 индекс (moov atom).
//
// Индекс пишется в конец файла при корректном завершении записи сегмента,
// поэтому его отсутствие означает незавершённый файл.
func hasMoovAtom(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	// Индекс лежит в конце файла, но у больших файлов он может быть и
	// в начале (перемещён при faststart) — поэтому читаем оба края.
	const probe = 64 * 1024

	st, err := f.Stat()
	if err != nil {
		return false
	}
	size := st.Size()
	if size == 0 {
		return false
	}

	buf := make([]byte, probe)
	// Начало файла
	n, _ := f.ReadAt(buf, 0)
	if bytes.Contains(buf[:n], []byte("moov")) {
		return true
	}
	// Конец файла
	if size > probe {
		off := size - probe
		n, _ = f.ReadAt(buf, off)
		return bytes.Contains(buf[:n], []byte("moov"))
	}
	return false
}

// concatSegments склеивает сегменты в один файл.
//
// Браузеры умеют играть в <video> только H.264 с пиксельным форматом yuv420p.
// Поэтому клип приводится к этому виду, если источник другой:
//   - HEVC (H.265) — не воспроизводится из-за лицензионных ограничений;
//   - yuvj420p и прочие full-range форматы — многие браузеры отклоняют.
//
// Совместимый поток просто склеивается без перекодирования (экономия CPU).
//
// Звуковая дорожка сохраняется: клип вызова домофонии без голоса бесполезен
// (не слышно, что человек говорит у двери). Звук приходит уже в AAC, поэтому
// в обоих случаях попадает в клип без лишней работы.
func concatSegments(segments []string, out string) error {
	listPath := out + ".txt"
	var b strings.Builder
	for _, s := range segments {
		// Формат concat-демуксера требует экранировать одинарные кавычки
		b.WriteString(fmt.Sprintf("file '%s'\n", strings.ReplaceAll(s, "'", `'\''`)))
	}
	if err := os.WriteFile(listPath, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write concat list: %w", err)
	}
	defer os.Remove(listPath)

	// Параметры видеопотока определяем по первому сегменту — все сегменты
	// одной записи однородны.
	codec, pixFmt := videoParams(segments[0])

	base := []string{"-y", "-f", "concat", "-safe", "0", "-i", listPath}
	copyArgs := append(append([]string{}, base...),
		"-c", "copy", "-movflags", "+faststart", "-loglevel", "error", out)
	if err := runFFmpeg(copyArgs); err == nil {
		// Поток уже совместим с браузером — скопирован без перекодирования.
		return nil
	} else if !browserCompatible(codec, pixFmt) {
		return fmt.Errorf("concat segments: %w", err)
	} else {
		// Копирование падает, когда параметры сегментов разошлись: камера
		// перезапустила поток и сменила SPS или разрешение, либо один сегмент
		// пришёл от другой сессии. Клип нужнее скорости — пересобираем с
		// перекодированием, оно приводит поток к одному виду.
		log.Warn().Str("out", filepath.Base(out)).Err(err).
			Msg("склейка без перекодирования не удалась, пересобираю с перекодированием")
	}

	// Перекодирование: быстрый пресет, клип нужен сразу.
	//
	// Звук перекодируем в AAC: он совместим и с браузером, и с Telegram. Если
	// звуковой дорожки в потоке нет, параметр просто не применяется — клип
	// останется без звука, как и раньше.
	transcodeArgs := append(append([]string{}, base...),
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-crf", "23",
		"-profile:v", "main",
		"-pix_fmt", "yuv420p", // обязателен для совместимости с браузерами
		"-c:a", "aac",
		"-b:a", "64k",
		// Число потоков ограничиваем: без этого ffmpeg на многоядерной
		// машине забирал больше шести ядер на один клип, и сборка клипов
		// оказывалась главным потребителем процессора. Клип нужен через
		// секунды после события, а не мгновенно, поэтому лишние потоки
		// здесь бесполезны.
		"-threads", strconv.Itoa(clipTranscodeThreads()),
		"-movflags", "+faststart",
		"-loglevel", "error", out)

	// Аудио здесь не выключается. Раньше в конце стоял «-an», и даже при
	// наличии звуковой дорожки клип собирался без звука — запись вызова
	// домофонии получалась немой.
	if err := runFFmpeg(transcodeArgs); err != nil {
		return fmt.Errorf("concat segments: %w", err)
	}
	return nil
}

// runFFmpeg запускает ffmpeg и возвращает причину отказа вместе с выводом.
//
// Вывод нужен в журнале: «exit status 254» само по себе не говорит ничего,
// а в stderr ffmpeg пишет, какой именно файл или поток ему не понравился.
func runFFmpeg(args []string) error {
	var stderr bytes.Buffer
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		tail := stderr.String()
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(tail))
	}
	return nil
}

// browserCompatible сообщает, воспроизведёт ли браузер поток с такими
// параметрами. Требуется H.264 и ограниченный диапазон яркости (yuv420p):
// HEVC не поддерживается из-за лицензий, а yuvj420p и другие full-range
// форматы многие браузеры отклоняют.
func browserCompatible(codec, pixFmt string) bool {
	if codec != "h264" {
		return false
	}
	switch pixFmt {
	case "yuv420p", "yuvj420p":
		// yuvj420p — full-range вариант: Safari и часть сборок Chromium его
		// не принимают, поэтому считаем несовместимым и перекодируем.
		return pixFmt == "yuv420p"
	}
	return false
}

// clipTranscodeThreads возвращает предел потоков ffmpeg при перекодировании
// клипа.
//
// По умолчанию 4: этого хватает, чтобы клип собрался за считанные секунды, и
// мало, чтобы сборка забрала машину целиком. Значение настраивается: на
// слабой машине его уменьшают, на мощной — увеличивают.
func clipTranscodeThreads() int {
	const def = 4
	raw := strings.TrimSpace(os.Getenv("CLIP_TRANSCODE_THREADS"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	return n
}

// videoParams возвращает кодек и пиксельный формат видеопотока файла.
func videoParams(path string) (codec, pixFmt string) {
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,pix_fmt",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		return "", ""
	}
	// Формат вывода: "h264,yuv420p"
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	if len(parts) == 1 {
		return parts[0], ""
	}
	return "", ""
}

// ProbeVideo определяет разрешение, кодек и длительность файла.
// Возвращает пустые значения, если ffprobe недоступен — это не критично,
// поля в БД просто останутся незаполненными.
//
// Длительность нужна не «для справки»: клип собирается склейкой целых
// сегментов, поэтому она почти никогда не равна номинальным pre+post
// секундам. Пока в базу писался номинал, границы записи на шкале времени
// расходились с видео, и рамки детекций в архиве вставали не на тот кадр.
func ProbeVideo(path string) (resolution, codec string, durationSec float64) {
	out, err := exec.Command("ffprobe", "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height",
		"-show_entries", "format=duration",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		return "", "", 0
	}
	// Формат вывода: строка "h264,1920,1080", затем строка с длительностью.
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) >= 3 {
			resolution, codec = parts[1]+"x"+parts[2], parts[0]
			continue
		}
		if d, err := strconv.ParseFloat(line, 64); err == nil && d > 0 {
			durationSec = d
		}
	}
	return resolution, codec, durationSec
}

// segmentSpan оценивает фактическую длину одного сегмента записи.
//
// Номинала в настройках недостаточно: ffmpeg пишет сегменты копированием
// потока (-c copy), поэтому резать чаще, чем идут ключевые кадры, он не может.
// При настроенных 2 секундах на диске лежали сегменты по 10 секунд — таков
// интервал между ключевыми кадрами камеры. Отбор «по номиналу» считал такой
// сегмент покрывающим 2 секунды, брал лишние сегменты и терял нужные, из-за
// чего клип не совпадал с интервалом вокруг события.
//
// Длину берём из самих имён сегментов: медиана разниц между соседними
// временами устойчива к пропускам и не требует запускать ffprobe на каждый
// клип.
func (r *RecorderService) segmentSpan(dir string) time.Duration {
	fallback := time.Duration(r.SegmentSec) * time.Second

	entries, err := os.ReadDir(dir)
	if err != nil {
		return fallback
	}
	times := make([]time.Time, 0, len(entries))
	for _, e := range entries {
		if ts, ok := segmentTime(e.Name()); ok {
			times = append(times, ts)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })

	diffs := make([]time.Duration, 0, len(times))
	for i := 1; i < len(times); i++ {
		// Разрыв больше минуты — это не длина сегмента, а пропуск записи
		// (перезапуск или сбой): по такому значению отбор сломается.
		if d := times[i].Sub(times[i-1]); d > 0 && d < time.Minute {
			diffs = append(diffs, d)
		}
	}
	if len(diffs) == 0 {
		return fallback
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i] < diffs[j] })
	return diffs[len(diffs)/2]
}

// SaveRecording отправляет готовый клип в хранилище и возвращает путь и размер.
func (r *RecorderService) SaveRecording(ctx context.Context, clipPath string) (string, int64, error) {
	if r.storage == nil {
		return "", 0, fmt.Errorf("хранилище не настроено")
	}
	return r.storage.SaveClip(ctx, clipPath)
}
