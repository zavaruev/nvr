package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// ErrRecorderNotFound — регистратор не найден по идентификатору.
var ErrRecorderNotFound = errors.New("регистратор не найден")

// RecorderRepo — хранилище видеорегистраторов и их каналов.
type RecorderRepo struct {
	db *pgxpool.Pool
}

func NewRecorderRepo(db *pgxpool.Pool) *RecorderRepo {
	return &RecorderRepo{db: db}
}

// recorderColumns — колонки регистратора в порядке чтения.
const recorderColumns = `id, name, vendor, host, port, username, password,
	model, firmware, serial, channels_total, online, last_seen_at, last_error,
	device_time, disks, created_at, updated_at`

// scanRecorder читает строку регистратора.
func scanRecorder(row interface {
	Scan(dest ...any) error
}) (*domain.Recorder, error) {
	var rec domain.Recorder
	var disksRaw []byte
	if err := row.Scan(&rec.ID, &rec.Name, &rec.Vendor, &rec.Host, &rec.Port,
		&rec.Username, &rec.Password, &rec.Model, &rec.Firmware, &rec.Serial,
		&rec.ChannelsTotal, &rec.Online, &rec.LastSeenAt, &rec.LastError,
		&rec.DeviceTime, &disksRaw, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	rec.HasPassword = rec.Password != ""
	// Пустой массив — обычное дело (диска нет), поэтому ошибку разбора
	// молча превращаем в пустой список: карточка важнее, чем подробности.
	rec.Disks = []domain.RecorderDisk{}
	if len(disksRaw) > 0 {
		_ = json.Unmarshal(disksRaw, &rec.Disks)
	}
	rec.Channels = []domain.RecorderChannel{}
	return &rec, nil
}

// List отдаёт все регистраторы с каналами.
func (r *RecorderRepo) List(ctx context.Context) ([]domain.Recorder, error) {
	rows, err := r.db.Query(ctx,
		`SELECT `+recorderColumns+` FROM recorders ORDER BY name, host`)
	if err != nil {
		return nil, fmt.Errorf("список регистраторов: %w", err)
	}
	defer rows.Close()

	out := []domain.Recorder{}
	index := map[uuid.UUID]int{}
	for rows.Next() {
		rec, err := scanRecorder(rows)
		if err != nil {
			return nil, fmt.Errorf("регистратор: %w", err)
		}
		index[rec.ID] = len(out)
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Каналы и имена подключённых камер — одним запросом на весь список, а
	// не по запросу на регистратор.
	chRows, err := r.db.Query(ctx, `
		SELECT rc.recorder_id, rc.channel, rc.name, rc.online, rc.recording,
		       rc.bitrate, rc.camera_id, COALESCE(c.name, '')
		FROM recorder_channels rc
		LEFT JOIN cameras c ON c.id = rc.camera_id
		ORDER BY rc.recorder_id, rc.channel`)
	if err != nil {
		return nil, fmt.Errorf("каналы регистраторов: %w", err)
	}
	defer chRows.Close()
	for chRows.Next() {
		var ch domain.RecorderChannel
		if err := chRows.Scan(&ch.RecorderID, &ch.Number, &ch.Name, &ch.Online,
			&ch.Recording, &ch.Bitrate, &ch.CameraID, &ch.CameraName); err != nil {
			return nil, err
		}
		pos, ok := index[ch.RecorderID]
		if !ok {
			continue
		}
		out[pos].Channels = append(out[pos].Channels, ch)
		if ch.CameraID != nil {
			out[pos].Attached++
		}
	}
	return out, chRows.Err()
}

// Get отдаёт один регистратор с каналами.
func (r *RecorderRepo) Get(ctx context.Context, id uuid.UUID) (*domain.Recorder, error) {
	row := r.db.QueryRow(ctx,
		`SELECT `+recorderColumns+` FROM recorders WHERE id = $1`, id)
	rec, err := scanRecorder(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecorderNotFound
		}
		return nil, fmt.Errorf("регистратор: %w", err)
	}

	chRows, err := r.db.Query(ctx, `
		SELECT rc.recorder_id, rc.channel, rc.name, rc.online, rc.recording,
		       rc.bitrate, rc.camera_id, COALESCE(c.name, '')
		FROM recorder_channels rc
		LEFT JOIN cameras c ON c.id = rc.camera_id
		WHERE rc.recorder_id = $1
		ORDER BY rc.channel`, id)
	if err != nil {
		return nil, fmt.Errorf("каналы регистратора: %w", err)
	}
	defer chRows.Close()
	for chRows.Next() {
		var ch domain.RecorderChannel
		if err := chRows.Scan(&ch.RecorderID, &ch.Number, &ch.Name, &ch.Online,
			&ch.Recording, &ch.Bitrate, &ch.CameraID, &ch.CameraName); err != nil {
			return nil, err
		}
		rec.Channels = append(rec.Channels, ch)
		if ch.CameraID != nil {
			rec.Attached++
		}
	}
	return rec, chRows.Err()
}

// Create добавляет регистратор.
func (r *RecorderRepo) Create(ctx context.Context, rec *domain.Recorder) error {
	disks, err := json.Marshal(rec.Disks)
	if err != nil {
		return fmt.Errorf("диски регистратора: %w", err)
	}
	_, err = r.db.Exec(ctx, `
		INSERT INTO recorders (id, name, vendor, host, port, username, password,
		                       model, firmware, serial, channels_total, online,
		                       last_error, disks, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
		        now(), now())`,
		rec.ID, rec.Name, rec.Vendor, rec.Host, rec.Port, rec.Username,
		rec.Password, rec.Model, rec.Firmware, rec.Serial, rec.ChannelsTotal,
		rec.Online, rec.LastError, disks)
	if err != nil {
		return fmt.Errorf("добавить регистратор: %w", err)
	}
	return nil
}

// Update сохраняет карточку регистратора.
func (r *RecorderRepo) Update(ctx context.Context, rec *domain.Recorder) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE recorders SET name = $2, vendor = $3, host = $4, port = $5,
		       username = $6, password = $7, updated_at = now()
		WHERE id = $1`,
		rec.ID, rec.Name, rec.Vendor, rec.Host, rec.Port, rec.Username,
		rec.Password)
	if err != nil {
		return fmt.Errorf("изменить регистратор: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRecorderNotFound
	}
	return nil
}

// Delete удаляет регистратор вместе с каналами (каскадом).
func (r *RecorderRepo) Delete(ctx context.Context, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `DELETE FROM recorders WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("удалить регистратор: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRecorderNotFound
	}
	return nil
}

// SavePoll записывает результат опроса: состояние устройства и его каналы.
//
// Каналы обновляются пачкой в одной транзакции: если бы часть записалась, а
// часть нет, карточка показывала бы кашу. Привязка канала к камере (camera_id)
// при этом не трогается — она наша, а не устройство.
func (r *RecorderRepo) SavePoll(ctx context.Context, rec *domain.Recorder,
	channels []domain.RecorderChannel) error {
	disks, err := json.Marshal(rec.Disks)
	if err != nil {
		return fmt.Errorf("диски регистратора: %w", err)
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("опрос регистратора: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE recorders SET online = $2, last_seen_at = $3, last_error = $4,
		       device_time = $5, model = $6, firmware = $7, serial = $8,
		       channels_total = $9, disks = $10, updated_at = now()
		WHERE id = $1`,
		rec.ID, rec.Online, rec.LastSeenAt, rec.LastError, rec.DeviceTime,
		rec.Model, rec.Firmware, rec.Serial, rec.ChannelsTotal, disks); err != nil {
		return fmt.Errorf("состояние регистратора: %w", err)
	}

	numbers := make([]int, 0, len(channels))
	for _, ch := range channels {
		numbers = append(numbers, ch.Number)
		if _, err := tx.Exec(ctx, `
			INSERT INTO recorder_channels (recorder_id, channel, name, online,
			                               recording, bitrate, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, now())
			ON CONFLICT (recorder_id, channel) DO UPDATE SET
				name = EXCLUDED.name, online = EXCLUDED.online,
				recording = EXCLUDED.recording, bitrate = EXCLUDED.bitrate,
				updated_at = now()`,
			rec.ID, ch.Number, ch.Name, ch.Online, ch.Recording, ch.Bitrate); err != nil {
			return fmt.Errorf("канал %d: %w", ch.Number, err)
		}
	}

	// Каналы, которых устройство больше не показывает, убираем — но только
	// если список непустой: пустой ответ означает сбой опроса, а не то, что
	// у регистратора пропали все каналы.
	if len(numbers) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM recorder_channels
			WHERE recorder_id = $1 AND NOT (channel = ANY($2))`,
			rec.ID, numbers); err != nil {
			return fmt.Errorf("удалить пропавшие каналы: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// MarkOffline помечает регистратор недоступным.
//
// Нужен, когда устройство не ответило: узнавать о пропаже каналов не надо —
// их состояние просто остаётся прежним до следующего удачного опроса.
func (r *RecorderRepo) MarkOffline(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE recorders SET online = false, last_error = $2, updated_at = now()
		WHERE id = $1`, id, reason)
	if err != nil {
		return fmt.Errorf("отметить регистратор недоступным: %w", err)
	}
	return nil
}

// SetChannelCamera связывает канал регистратора с камерой NVR (или снимает
// связь, если cameraID == nil).
func (r *RecorderRepo) SetChannelCamera(ctx context.Context, recorderID uuid.UUID, channel int, cameraID *uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE recorder_channels SET camera_id = $3, updated_at = now()
		WHERE recorder_id = $1 AND channel = $2`, recorderID, channel, cameraID)
	if err != nil {
		return fmt.Errorf("привязка канала: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("канал %d не найден у регистратора", channel)
	}
	return nil
}

// RecorderByCamera находит регистратор и канал, с которых заведена камера.
//
// Нужен архиву: по камере понять, откуда можно взять записи помимо нашего
// хранилища. ErrRecorderNotFound — камера не с регистратора.
func (r *RecorderRepo) RecorderByCamera(ctx context.Context, cameraID uuid.UUID) (*domain.Recorder, *domain.RecorderChannel, error) {
	var ch domain.RecorderChannel
	err := r.db.QueryRow(ctx, `
		SELECT rc.recorder_id, rc.channel, rc.name, rc.online, rc.recording, rc.bitrate
		FROM recorder_channels rc
		WHERE rc.camera_id = $1
		LIMIT 1`, cameraID).Scan(&ch.RecorderID, &ch.Number, &ch.Name,
		&ch.Online, &ch.Recording, &ch.Bitrate)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrRecorderNotFound
		}
		return nil, nil, fmt.Errorf("канал камеры: %w", err)
	}
	rec, err := r.Get(ctx, ch.RecorderID)
	if err != nil {
		return nil, nil, err
	}
	ch.CameraID = &cameraID
	return rec, &ch, nil
}
