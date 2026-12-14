package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nvr/backend/internal/domain"
	"github.com/rs/zerolog/log"
)

// heatmapRetentionDays — сколько хранить тепловую карту.
//
// Отдельно от глубины хранения записей: карта — это сводка, а не запись, и
// её срок не должен зависеть от того, сколько дней хранится архив.
const heatmapRetentionDays = 90

// RetentionService удаляет устаревшие снимки и записи по глубине хранения
// из настроек сервера. Работает и с MinIO, и с локальным диском.
type RetentionService struct {
	storage *StorageService
	db      RetentionDB

	// Ограничитель частоты предупреждения о чужом месте на диске.
	warnMu       sync.Mutex
	lastDiskWarn time.Time
}

// RetentionDB — доступ к метаданным архива (реализуется репозиторием postgres).
type RetentionDB interface {
	// ExpiredRecordings возвращает записи старше cutoff: id и путь к файлу.
	ExpiredRecordings(ctx context.Context, cutoff time.Time) ([]domain.ExpiredItem, error)
	// ExpiredEvents возвращает события со снимками старше cutoff.
	ExpiredEvents(ctx context.Context, cutoff time.Time) ([]domain.ExpiredItem, error)
	// OldestRecordings возвращает N самых старых записей — для очистки по
	// свободному месту, когда срок хранения ещё не истёк.
	OldestRecordings(ctx context.Context, limit int) ([]domain.ExpiredItem, error)
	// ArchiveBytes — суммарный размер архива: нужен, чтобы не вычищать его
	// впустую, когда место на диске занято не записями.
	ArchiveBytes(ctx context.Context) (int64, error)
	// DeleteRecordings удаляет записи по id.
	DeleteRecordings(ctx context.Context, ids []string) error
	// PruneHeatmap удаляет клетки тепловой карты старше cutoff.
	PruneHeatmap(ctx context.Context, cutoff time.Time) (int64, error)
	// ClearEventSnapshots обнуляет ссылки на снимки у событий.
	ClearEventSnapshots(ctx context.Context, ids []string) error
}

func NewRetentionService(storage *StorageService, db RetentionDB) *RetentionService {
	return &RetentionService{storage: storage, db: db}
}

// RunOnce выполняет один проход очистки по текущим настройкам.
// Возвращает число удалённых файлов и освобождённый объём.
func (r *RetentionService) RunOnce(ctx context.Context, settings *domain.ServerSettings) (int, int64) {
	if settings == nil || r.db == nil {
		return 0, 0
	}

	deleted, freed := 0, int64(0)

	// Записи видео
	if settings.Storage.RetentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -settings.Storage.RetentionDays)
		items, err := r.db.ExpiredRecordings(ctx, cutoff)
		if err != nil {
			log.Warn().Err(err).Msg("очистка: не удалось получить устаревшие записи")
		} else if len(items) > 0 {
			ids := make([]string, 0, len(items))
			for _, it := range items {
				if sz := r.removeFile(ctx, it.Path); sz > 0 {
					freed += sz
				}
				ids = append(ids, it.ID)
			}
			if err := r.db.DeleteRecordings(ctx, ids); err != nil {
				log.Warn().Err(err).Msg("очистка: не удалось удалить записи из БД")
			}
			deleted += len(ids)
			log.Info().Int("count", len(ids)).Int("days", settings.Storage.RetentionDays).
				Msg("очистка: удалены устаревшие записи")
		}
	}

	// Снимки событий
	if settings.Snapshots.RetentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -settings.Snapshots.RetentionDays)
		items, err := r.db.ExpiredEvents(ctx, cutoff)
		if err != nil {
			log.Warn().Err(err).Msg("очистка: не удалось получить устаревшие снимки")
		} else if len(items) > 0 {
			ids := make([]string, 0, len(items))
			for _, it := range items {
				if sz := r.removeFile(ctx, it.Path); sz > 0 {
					freed += sz
				}
				ids = append(ids, it.ID)
			}
			// Сами события детекции нужны для статистики — обнуляем только снимок
			if err := r.db.ClearEventSnapshots(ctx, ids); err != nil {
				log.Warn().Err(err).Msg("очистка: не удалось очистить ссылки на снимки")
			}
			deleted += len(ids)
			log.Info().Int("count", len(ids)).Int("days", settings.Snapshots.RetentionDays).
				Msg("очистка: удалены устаревшие снимки")
		}
	}

	// Тепловая карта: клетки старше heatmapRetentionDays. Срок свой, а не из
	// настроек: карта — это сводка, а не запись, и хранить её столько же,
	// сколько архив, незачем; но и терять через неделю жалко.
	if n, err := r.db.PruneHeatmap(ctx, time.Now().AddDate(0, 0, -heatmapRetentionDays)); err != nil {
		log.Warn().Err(err).Msg("очистка: не удалось удалить старые тепловые карты")
	} else if n > 0 {
		deleted++ // считаем как удалённую единицу: отчёт «что убрано» общий
		log.Info().Int64("rows", n).Msg("очистка: удалены старые тепловые карты")
	}

	// Предел заполнения диска проверяем последним: сначала убираем то, у чего
	// истёк срок, и только потом трогаем записи, которые ещё «молодые».
	if n, freedBytes := r.enforceDiskLimit(ctx, settings.Storage); n > 0 {
		deleted += n
		freed += freedBytes
	}

	return deleted, freed
}

// CheckDisk проверяет занятость диска и при необходимости удаляет старые
// записи. Вызывается чаще полной очистки: диск заполняется быстрее, чем
// проходит час между проходами по сроку хранения.
func (r *RetentionService) CheckDisk(ctx context.Context, settings *domain.ServerSettings) (int, int64) {
	if settings == nil {
		return 0, 0
	}
	return r.enforceDiskLimit(ctx, settings.Storage)
}

// enforceDiskLimit удаляет самые старые записи, пока занятость диска не
// опустится до предела из настроек.
//
// Зачем второй предел вместе с глубиной хранения: сутки записи с 27 камер —
// это десятки гигабайт, и диск кончается раньше, чем истекают сутки. Тогда
// останавливается всё сразу — Postgres не может записать даже lock-файл
// (случай 07.12.2026). Свободное место важнее срока: лучше потерять старый
// час архива, чем сервер целиком.
//
// Удаление идёт как в регистраторе: самыми старыми записями, порциями, до
// нужного запаса. Но у архива есть пол — доля раздела, ниже которой мы его
// не срезаем. Без пола получалось так (13.12.2026): раздел забил кеш сборки
// Docker, очистка честно удаляла записи одну за другой, дошла до последней
// и только после этого написала «место занято не записями». Человек при
// этом остался без архива вообще. Теперь при таком раскладе мы не трогаем
// записи вовсе и сразу говорим, кто занял место.
func (r *RetentionService) enforceDiskLimit(ctx context.Context, cfg domain.StorageConfig) (int, int64) {
	if r.db == nil || cfg.MaxUsedPercent <= 0 {
		return 0, 0
	}
	// Для MinIO место считает сам S3, локальный диск тут ни при чём.
	if cfg.Backend != "" && cfg.Backend != "local" {
		return 0, 0
	}

	path := archiveRoot(cfg.LocalPath)
	used, total, free, ok := diskUsage(path)
	if !ok || used <= cfg.MaxUsedPercent {
		return 0, 0
	}

	// Цель с запасом в два процента: без него следующий проход через час
	// снова упрётся в порог, а камера всё это время пишет в полный диск.
	target := cfg.MaxUsedPercent - 2
	if target < 10 {
		target = 10
	}

	// Пол архива — 1% раздела, но не меньше 512 МиБ и не больше четверти
	// раздела: на маленьком диске процент слишком мал, чтобы что-то значить,
	// а на большом 1% уже десятки гигабайт.
	minKeep := archiveKeepMinimum(total)

	archiveBytes, err := r.db.ArchiveBytes(ctx)
	if err != nil {
		// Без размера архива удалять нельзя: можно снова снести всё.
		log.Warn().Err(err).Msg("очистка по месту: не удалось узнать размер архива, записи не трогаю")
		r.warnDiskFull(path, used, cfg.MaxUsedPercent, total, free, 0)
		return 0, 0
	}
	if archiveBytes <= minKeep {
		// Место занято не архивом — удаление записей ничего не даст.
		log.Warn().Int64("archive_bytes", archiveBytes).Int64("keep_min_bytes", minKeep).
			Float64("used_percent", used).Float64("limit_percent", cfg.MaxUsedPercent).
			Msg("очистка по месту: архив уже меньше неснижаемого остатка, записи не удаляю")
		r.warnDiskFull(path, used, cfg.MaxUsedPercent, total, free, 0)
		return 0, 0
	}

	deleted, freed := 0, int64(0)
	const batch = 50
	for iter := 0; iter < 200; iter++ {
		used, _, _, ok = diskUsage(path)
		if !ok || used <= target {
			break
		}
		// Пол проверяем до чтения порции: остаток архива после удаления
		// не должен опуститься ниже неснижаемого.
		if archiveBytes-freed <= minKeep {
			break
		}
		items, err := r.db.OldestRecordings(ctx, batch)
		if err != nil {
			log.Warn().Err(err).Msg("очистка по месту: не удалось получить старые записи")
			break
		}
		if len(items) == 0 {
			break
		}

		ids := make([]string, 0, len(items))
		for _, it := range items {
			// Файла может уже не быть (удалён вручную) — тогда размер
			// остаётся неизвестным, и пол мы не сдвигаем.
			if sz := r.removeFile(ctx, it.Path); sz > 0 {
				freed += sz
			}
			ids = append(ids, it.ID)
		}
		if err := r.db.DeleteRecordings(ctx, ids); err != nil {
			log.Warn().Err(err).Msg("очистка по месту: не удалось удалить записи из БД")
			break
		}
		deleted += len(ids)
	}

	if deleted > 0 {
		used, _, _, _ = diskUsage(path)
		log.Warn().Int("count", deleted).Int64("freed_bytes", freed).
			Float64("used_percent", used).Float64("limit_percent", cfg.MaxUsedPercent).
			Msg("очистка по месту: диск был заполнен, старые записи удалены")
	}

	// Очистка не помогла — значит место занимает не архив. Без этого
	// сообщения видно только «записи удаляются, а диск полный»: 07.12.2026
	// раздел забил кеш сборки Docker, и архив вычищался напрасно.
	if used, totalBytes, freeBytes, ok := diskUsage(path); ok && used > cfg.MaxUsedPercent {
		r.warnDiskFull(path, used, cfg.MaxUsedPercent, totalBytes, freeBytes, deleted)
	}
	return deleted, freed
}

// archiveKeepMinimum — неснижаемый остаток архива для раздела такого размера.
//
// Смысл пола: при переполненном диске очистка не должна сносить архив до
// последней записи, если место занял не он. Берём 1% раздела: на диске в
// терабайт это 10 ГБ архива, которые всегда остаются. На маленьком разделе
// процент слишком мал, поэтому есть нижняя граница в 512 МиБ; и на совсем
// маленьком разделе пол не может превышать его четверти — иначе очистка
// вообще не смогла бы освободить место.
func archiveKeepMinimum(totalBytes int64) int64 {
	minKeep := totalBytes / 100
	if minKeep < 512<<20 {
		minKeep = 512 << 20
	}
	if quarter := totalBytes / 4; minKeep > quarter {
		minKeep = quarter
	}
	return minKeep
}

// warnDiskFull пишет предупреждение не чаще раза в час: проверка идёт
// каждые пять минут, и без ограничения журнал превратился бы в поток
// одинаковых строк, среди которых не видно настоящих проблем.
func (r *RetentionService) warnDiskFull(path string, used, limit float64, total, free int64, deleted int) {
	r.warnMu.Lock()
	if time.Since(r.lastDiskWarn) < time.Hour {
		r.warnMu.Unlock()
		return
	}
	r.lastDiskWarn = time.Now()
	r.warnMu.Unlock()

	log.Error().Str("path", path).
		Float64("used_percent", used).Float64("limit_percent", limit).
		Int64("total_bytes", total).Int64("free_bytes", free).Int("deleted", deleted).
		Msg("очистка по месту: диск заполнен, но освобождать нечего — " +
			"место занято не записями (проверьте кеш сборки Docker и журналы)")
}

// archiveRoot возвращает каталог, по которому судить о свободном месте.
//
// Идём вверх по пути, пока не найдём существующий каталог: папка архива
// может быть ещё не создана, но раздел, на который она ляжет, уже известен.
func archiveRoot(localPath string) string {
	p := strings.TrimSpace(localPath)
	if p == "" {
		return "/"
	}
	for i := 0; i < 16; i++ {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return "/"
}

// diskUsage считает занятость раздела, на котором лежит путь.
func diskUsage(path string) (usedPercent float64, totalBytes, freeBytes int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, false
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	free := int64(st.Bavail) * int64(st.Bsize)
	if total <= 0 {
		return 0, 0, 0, false
	}
	used := float64(total-free) / float64(total) * 100
	return used, total, free, true
}

// removeFile удаляет файл и возвращает его размер.
// Для MinIO удаляет объект из бакета, для локального пути — файл с диска.
func (r *RetentionService) removeFile(ctx context.Context, storedPath string) int64 {
	if storedPath == "" {
		return 0
	}

	switch {
	case strings.HasPrefix(storedPath, "minio:"):
		if r.storage == nil || r.storage.videoRepo == nil {
			return 0
		}
		key := strings.TrimPrefix(storedPath, "minio:")
		// Размер узнаём до удаления
		size := int64(0)
		if info, err := r.storage.videoRepo.Stat(ctx, key); err == nil {
			size = info
		}
		if err := r.storage.videoRepo.Delete(ctx, key); err != nil {
			log.Debug().Err(err).Str("key", key).Msg("очистка: не удалось удалить объект")
			return 0
		}
		return size

	case strings.HasPrefix(storedPath, "local:"):
		p := strings.TrimPrefix(storedPath, "local:")
		fi, err := os.Stat(p)
		if err != nil {
			return 0
		}
		size := fi.Size()
		if err := os.Remove(p); err != nil {
			log.Debug().Err(err).Str("path", p).Msg("очистка: не удалось удалить файл")
			return 0
		}
		// Убираем пустые каталоги камеры/даты, чтобы не копить пустые папки
		pruneEmptyDirs(filepath.Dir(p))
		return size
	}

	return 0
}

// pruneEmptyDirs удаляет пустые каталоги вверх по дереву (не глубже корня хранилища).
func pruneEmptyDirs(dir string) {
	for i := 0; i < 3; i++ {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// sizeOf возвращает размер объекта без удаления: из MinIO или с диска.
func (r *RetentionService) sizeOf(ctx context.Context, storedPath string) int64 {
	if storedPath == "" {
		return 0
	}
	switch {
	case strings.HasPrefix(storedPath, "minio:"):
		if r.storage == nil || r.storage.videoRepo == nil {
			return 0
		}
		key := strings.TrimPrefix(storedPath, "minio:")
		if size, err := r.storage.videoRepo.Stat(ctx, key); err == nil {
			return size
		}
	case strings.HasPrefix(storedPath, "local:"):
		p := strings.TrimPrefix(storedPath, "local:")
		if fi, err := os.Stat(p); err == nil {
			return fi.Size()
		}
	}
	return 0
}

// ExpiredReport описывает, что будет удалено при следующем проходе.
// Используется в интерфейсе, чтобы показать последствия настроек.
type ExpiredReport struct {
	Recordings int   `json:"recordings"`
	Snapshots  int   `json:"snapshots"`
	TotalSize  int64 `json:"total_size"`
	// Занятость раздела с архивом: без неё настройку «не больше 85%»
	// приходится выставлять наугад.
	DiskUsedPercent float64 `json:"disk_used_percent"`
	DiskTotalBytes  int64   `json:"disk_total_bytes"`
	DiskFreeBytes   int64   `json:"disk_free_bytes"`
}

// Preview считает, сколько объектов попадёт под очистку при текущих настройках,
// ничего не удаляя.
func (r *RetentionService) Preview(ctx context.Context, settings *domain.ServerSettings) (*ExpiredReport, error) {
	if settings == nil || r.db == nil {
		return &ExpiredReport{}, nil
	}
	rep := &ExpiredReport{}
	if used, total, free, ok := diskUsage(archiveRoot(settings.Storage.LocalPath)); ok {
		rep.DiskUsedPercent = used
		rep.DiskTotalBytes = total
		rep.DiskFreeBytes = free
	}

	if settings.Storage.RetentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -settings.Storage.RetentionDays)
		items, err := r.db.ExpiredRecordings(ctx, cutoff)
		if err != nil {
			return nil, fmt.Errorf("recordings: %w", err)
		}
		rep.Recordings = len(items)
		for _, it := range items {
			rep.TotalSize += r.sizeOf(ctx, it.Path)
		}
	}

	if settings.Snapshots.RetentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -settings.Snapshots.RetentionDays)
		items, err := r.db.ExpiredEvents(ctx, cutoff)
		if err != nil {
			return nil, fmt.Errorf("snapshots: %w", err)
		}
		rep.Snapshots = len(items)
		for _, it := range items {
			rep.TotalSize += r.sizeOf(ctx, it.Path)
		}
	}

	return rep, nil
}
