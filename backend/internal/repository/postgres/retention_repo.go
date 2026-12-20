package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// RetentionRepo — доступ к архиву для сервиса очистки.
type RetentionRepo struct {
	db *pgxpool.Pool
}

func NewRetentionRepo(db *pgxpool.Pool) *RetentionRepo {
	return &RetentionRepo{db: db}
}

// ArchiveBytes возвращает суммарный размер архива по данным о записях.
//
// Нужен очистке по месту: прежде чем удалять записи, надо знать, сколько
// занимает сам архив. Иначе не отличить «диск заполнил архив» от «диск
// заполнило что-то другое», и архив вычищается впустую (случай 13.12.2026:
// место занял кеш сборки Docker, а удалились все записи).
func (r *RetentionRepo) ArchiveBytes(ctx context.Context) (int64, error) {
	var n int64
	if err := r.db.QueryRow(ctx,
		`SELECT COALESCE(SUM(file_size), 0) FROM recordings`).Scan(&n); err != nil {
		return 0, fmt.Errorf("sum recordings size: %w", err)
	}
	return n, nil
}

// ExpiredRecordings возвращает завершённые записи старше cutoff.
//
// Защищённые записи не отдаём: оператор пометил их как нужные, и
// очистка по сроку не должна их трогать. Условие стоит в SQL, а не
// отбором в коде: очистка берёт записи порциями (и по месту на диске
// делает несколько проходов), и «пропущенные» каждый раз занимали бы
// место в порции, из-за чего очистка считала бы себя законченной.
func (r *RetentionRepo) ExpiredRecordings(ctx context.Context, cutoff time.Time) ([]domain.ExpiredItem, error) {
	const q = `
		SELECT id::text, COALESCE(file_path, '')
		FROM recordings
		WHERE end_time < $1 AND file_path IS NOT NULL AND file_path <> ''
		  AND NOT protected`

	rows, err := r.db.Query(ctx, q, cutoff)
	if err != nil {
		return nil, fmt.Errorf("query expired recordings: %w", err)
	}
	defer rows.Close()

	var out []domain.ExpiredItem
	for rows.Next() {
		var it domain.ExpiredItem
		if err := rows.Scan(&it.ID, &it.Path); err != nil {
			return nil, fmt.Errorf("scan expired recording: %w", err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// OldestRecordings возвращает заданное число самых старых записей архива.
//
// Нужно для очистки по свободному месту: когда диск заполнен, срок хранения
// уже не важен — удалять приходится то, что лежит дольше всего.
func (r *RetentionRepo) OldestRecordings(ctx context.Context, limit int) ([]domain.ExpiredItem, error) {
	if limit <= 0 {
		return nil, nil
	}
	const q = `
		SELECT id::text, COALESCE(file_path, '')
		FROM recordings
		WHERE file_path IS NOT NULL AND file_path <> '' AND end_time IS NOT NULL
		  AND NOT protected
		ORDER BY end_time ASC
		LIMIT $1`

	rows, err := r.db.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("query oldest recordings: %w", err)
	}
	defer rows.Close()

	var out []domain.ExpiredItem
	for rows.Next() {
		var it domain.ExpiredItem
		if err := rows.Scan(&it.ID, &it.Path); err != nil {
			return nil, fmt.Errorf("scan oldest recording: %w", err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ExpiredEvents возвращает события со снимками старше cutoff.
//
// Защищённое событие очистка не трогает — ни снимок, ни саму запись: в
// этом и смысл защиты.
func (r *RetentionRepo) ExpiredEvents(ctx context.Context, cutoff time.Time) ([]domain.ExpiredItem, error) {
	const q = `
		SELECT id::text, COALESCE(snapshot_path, '')
		FROM detection_events
		WHERE timestamp < $1 AND snapshot_path IS NOT NULL AND snapshot_path <> ''
		  AND NOT protected`

	rows, err := r.db.Query(ctx, q, cutoff)
	if err != nil {
		return nil, fmt.Errorf("query expired snapshots: %w", err)
	}
	defer rows.Close()

	var out []domain.ExpiredItem
	for rows.Next() {
		var it domain.ExpiredItem
		if err := rows.Scan(&it.ID, &it.Path); err != nil {
			return nil, fmt.Errorf("scan expired snapshot: %w", err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// DeleteRecordings удаляет записи архива по идентификаторам.
func (r *RetentionRepo) DeleteRecordings(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := r.db.Exec(ctx, `DELETE FROM recordings WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return fmt.Errorf("delete recordings: %w", err)
	}
	return nil
}

// ClearEventSnapshots обнуляет ссылки на снимки, оставляя сами события.
// События нужны для статистики, поэтому их не удаляем — только картинку.
func (r *RetentionRepo) ClearEventSnapshots(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := r.db.Exec(ctx,
		`UPDATE detection_events SET snapshot_path = NULL WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return fmt.Errorf("clear event snapshots: %w", err)
	}
	return nil
}

// StorageUsage возвращает текущий объём архива по данным БД.
func (r *RetentionRepo) StorageUsage(ctx context.Context) (recordingsBytes, snapshotsCount int64, err error) {
	row := r.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(file_size), 0) FROM recordings`)
	if err = row.Scan(&recordingsBytes); err != nil {
		return 0, 0, fmt.Errorf("sum recordings: %w", err)
	}

	row = r.db.QueryRow(ctx, `
		SELECT COUNT(*) FROM detection_events WHERE snapshot_path IS NOT NULL`)
	if err = row.Scan(&snapshotsCount); err != nil {
		return 0, 0, fmt.Errorf("count snapshots: %w", err)
	}
	return recordingsBytes, snapshotsCount, nil
}

// PruneHeatmap удаляет клетки тепловой карты старше cutoff.
//
// Возвращает число удалённых строк: по нему видно в журнале, работала ли
// очистка, — иначе «карта не растёт» и «очистка молча ничего не делает»
// неотличимы.
func (r *RetentionRepo) PruneHeatmap(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.db.Exec(ctx, `DELETE FROM heatmap_cells WHERE bucket < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
