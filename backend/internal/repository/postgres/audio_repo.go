package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// AudioRepo — настройки звука камер и события аудиодетекции.
type AudioRepo struct {
	db *pgxpool.Pool
}

func NewAudioRepo(db *pgxpool.Pool) *AudioRepo {
	return &AudioRepo{db: db}
}

// GetSettings возвращает настройки звука камеры, создавая их при отсутствии.
func (r *AudioRepo) GetSettings(ctx context.Context, cameraID uuid.UUID) (*domain.AudioSettings, error) {
	const q = `
		INSERT INTO audio_settings (camera_id) VALUES ($1)
		ON CONFLICT (camera_id) DO UPDATE SET camera_id = EXCLUDED.camera_id
		RETURNING camera_id, has_microphone, enabled, volume, source_codec,
		          transcode, detect_audio, audio_events, audio_threshold, detect_speech,
		          speaker_enabled, speaker_codec, voice_gateway_enabled,
		          voice_gateway_settings, updated_at`

	var s domain.AudioSettings
	err := r.db.QueryRow(ctx, q, cameraID).Scan(
		&s.CameraID, &s.HasMicrophone, &s.Enabled, &s.Volume, &s.SourceCodec,
		&s.Transcode, &s.DetectAudio, &s.AudioEvents, &s.AudioThreshold, &s.DetectSpeech,
		&s.SpeakerEnabled, &s.SpeakerCodec, &s.VoiceGatewayEnabled,
		&s.VoiceGatewaySettings, &s.UpdatedAt,
	)
	if err != nil {
		// Камеры нет: вставка строки настроек нарушает ссылочную целостность.
		// Это не сбой сервера, а обычная ситуация — в раскладке нативного
		// клиента могла остаться удалённая камера. Возвращаем признак «не
		// найдено», чтобы обработчик ответил 404, а не 500: иначе клиент
		// видит «Internal Server Error» и не понимает причины.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get audio settings: %w", err)
	}
	if s.AudioEvents == nil {
		s.AudioEvents = []string{}
	}
	if s.VoiceGatewaySettings == nil {
		s.VoiceGatewaySettings = map[string]any{}
	}
	return &s, nil
}

// GetSettingsIfExists возвращает настройки без создания записи.
// Используется фоновыми задачами, чтобы не плодить строки.
func (r *AudioRepo) GetSettingsIfExists(ctx context.Context, cameraID uuid.UUID) (*domain.AudioSettings, error) {
	const q = `
		SELECT camera_id, has_microphone, enabled, volume, source_codec,
		       transcode, detect_audio, audio_events, audio_threshold, detect_speech,
		       speaker_enabled, speaker_codec, voice_gateway_enabled,
		       voice_gateway_settings, updated_at
		FROM audio_settings WHERE camera_id = $1`

	var s domain.AudioSettings
	err := r.db.QueryRow(ctx, q, cameraID).Scan(
		&s.CameraID, &s.HasMicrophone, &s.Enabled, &s.Volume, &s.SourceCodec,
		&s.Transcode, &s.DetectAudio, &s.AudioEvents, &s.AudioThreshold, &s.DetectSpeech,
		&s.SpeakerEnabled, &s.SpeakerCodec, &s.VoiceGatewayEnabled,
		&s.VoiceGatewaySettings, &s.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get audio settings: %w", err)
	}
	if s.AudioEvents == nil {
		s.AudioEvents = []string{}
	}
	if s.VoiceGatewaySettings == nil {
		s.VoiceGatewaySettings = map[string]any{}
	}
	return &s, nil
}

// ListWithMicrophone возвращает камеры, у которых есть микрофон и звук включён.
// Нужно сервису аудио, чтобы запускать транскодирование только там, где надо.
func (r *AudioRepo) ListWithMicrophone(ctx context.Context) ([]domain.AudioSettings, error) {
	const q = `
		SELECT camera_id, has_microphone, enabled, volume, source_codec,
		       transcode, detect_audio, audio_events, audio_threshold, detect_speech,
		       speaker_enabled, speaker_codec, voice_gateway_enabled,
		       voice_gateway_settings, updated_at
		FROM audio_settings
		WHERE has_microphone = true AND enabled = true`

	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list audio settings: %w", err)
	}
	defer rows.Close()

	out := make([]domain.AudioSettings, 0)
	for rows.Next() {
		var s domain.AudioSettings
		if err := rows.Scan(
			&s.CameraID, &s.HasMicrophone, &s.Enabled, &s.Volume, &s.SourceCodec,
			&s.Transcode, &s.DetectAudio, &s.AudioEvents, &s.AudioThreshold, &s.DetectSpeech,
			&s.SpeakerEnabled, &s.SpeakerCodec, &s.VoiceGatewayEnabled,
			&s.VoiceGatewaySettings, &s.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan audio settings: %w", err)
		}
		if s.AudioEvents == nil {
			s.AudioEvents = []string{}
		}
		if s.VoiceGatewaySettings == nil {
			s.VoiceGatewaySettings = map[string]any{}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UpdateSettings применяет частичное обновление настроек звука.
//
// Сначала строка настроек гарантируется вставкой, и только потом обновляется.
// Одним INSERT ... ON CONFLICT DO UPDATE этого сделать нельзя: на камере без
// строки срабатывает ветка INSERT, а она вставляет только camera_id — присланные
// значения теряются, и первый PATCH молча остаётся с умолчаниями (на живой
// камере: {"speaker_enabled": true} отвечал 200, а чтение возвращало false).
// Отдельный UPDATE читает значения после вставки и COALESCE применяет их к ним.
func (r *AudioRepo) UpdateSettings(ctx context.Context, cameraID uuid.UUID, req domain.UpdateAudioSettingsRequest) (*domain.AudioSettings, error) {
	// Вставка и обновление идут одной транзакцией: если обновление не удастся
	// (отменили запрос, порвалась связь), строка с умолчаниями не останется
	// в базе. Иначе PATCH вернул бы ошибку, а следующее чтение нашло бы
	// «применённые» умолчания вместо присланных значений.
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin audio settings update: %w", err)
	}
	// После успешного Commit откат уже ничего не делает.
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`INSERT INTO audio_settings (camera_id) VALUES ($1) ON CONFLICT (camera_id) DO NOTHING`,
		cameraID,
	); err != nil {
		return nil, fmt.Errorf("create audio settings: %w", err)
	}

	const q = `
		UPDATE audio_settings SET
			has_microphone  = COALESCE($2, has_microphone),
			enabled         = COALESCE($3, enabled),
			volume          = COALESCE($4, volume),
			source_codec    = COALESCE($5, source_codec),
			transcode       = COALESCE($6, transcode),
			detect_audio    = COALESCE($7, detect_audio),
			audio_events    = COALESCE($8, audio_events),
			audio_threshold = COALESCE($9, audio_threshold),
			speaker_enabled = COALESCE($10, speaker_enabled),
			speaker_codec   = COALESCE($11, speaker_codec),
			detect_speech   = COALESCE($12, detect_speech),
			voice_gateway_enabled  = COALESCE($13, voice_gateway_enabled),
			voice_gateway_settings = COALESCE($14, voice_gateway_settings),
			updated_at      = now()
		WHERE camera_id = $1
		RETURNING camera_id, has_microphone, enabled, volume, source_codec,
		          transcode, detect_audio, audio_events, audio_threshold, detect_speech,
		          speaker_enabled, speaker_codec, voice_gateway_enabled,
		          voice_gateway_settings, updated_at`

	var s domain.AudioSettings
	err = tx.QueryRow(ctx, q,
		cameraID, req.HasMicrophone, req.Enabled, req.Volume, req.SourceCodec,
		req.Transcode, req.DetectAudio, req.AudioEvents, req.AudioThreshold,
		req.SpeakerEnabled, req.SpeakerCodec, req.DetectSpeech,
		req.VoiceGatewayEnabled, req.VoiceGatewaySettings,
	).Scan(
		&s.CameraID, &s.HasMicrophone, &s.Enabled, &s.Volume, &s.SourceCodec,
		&s.Transcode, &s.DetectAudio, &s.AudioEvents, &s.AudioThreshold, &s.DetectSpeech,
		&s.SpeakerEnabled, &s.SpeakerCodec, &s.VoiceGatewayEnabled,
		&s.VoiceGatewaySettings, &s.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update audio settings: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit audio settings: %w", err)
	}
	if s.AudioEvents == nil {
		s.AudioEvents = []string{}
	}
	if s.VoiceGatewaySettings == nil {
		s.VoiceGatewaySettings = map[string]any{}
	}
	return &s, nil
}

// --- События аудиодетекции ---

// SaveEvent сохраняет событие аудиодетекции.
func (r *AudioRepo) SaveEvent(ctx context.Context, ev *domain.AudioEvent) error {
	meta := ev.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO audio_events (camera_id, timestamp, event_class, confidence,
		                          loudness_db, duration_sec, transcript, clip_path, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7,''), NULLIF($8,''), $9)
		RETURNING id, created_at`,
		ev.CameraID, ev.Timestamp, ev.EventClass, ev.Confidence,
		ev.LoudnessDB, ev.DurationSec, ev.Transcript, ev.ClipPath, meta,
	).Scan(&ev.ID, new(string))
}

// ListEvents возвращает события аудиодетекции с пагинацией.
func (r *AudioRepo) ListEvents(ctx context.Context, cameraID *uuid.UUID, class string, page, pageSize int) ([]domain.AudioEvent, int64, error) {
	where := "WHERE 1=1"
	args := []any{}
	idx := 1

	if cameraID != nil {
		where += " AND e.camera_id = $" + strconv.Itoa(idx)
		args = append(args, cameraID.String())
		idx++
	}
	if class != "" {
		where += " AND e.event_class = $" + strconv.Itoa(idx)
		args = append(args, class)
		idx++
	}

	var total int64
	if err := r.db.QueryRow(ctx,
		"SELECT COUNT(*) FROM audio_events e "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audio events: %w", err)
	}

	// COALESCE обязателен: nullable-поля иначе ломают Scan и события
	// молча пропадают (уже сталкивались с этим в detection_events).
	q := `SELECT e.id, e.camera_id, e.timestamp, e.event_class, e.confidence,
	             e.loudness_db, e.duration_sec, COALESCE(e.transcript,''),
	             COALESCE(e.clip_path,''), COALESCE(e.metadata,'{}'),
	             COALESCE(c.name,'')
	      FROM audio_events e
	      LEFT JOIN cameras c ON c.id = e.camera_id ` + where +
		` ORDER BY e.timestamp DESC LIMIT $` + strconv.Itoa(idx) +
		` OFFSET $` + strconv.Itoa(idx+1)

	args = append(args, pageSize, (page-1)*pageSize)

	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list audio events: %w", err)
	}
	defer rows.Close()

	out := make([]domain.AudioEvent, 0)
	for rows.Next() {
		var ev domain.AudioEvent
		var meta []byte
		if err := rows.Scan(&ev.ID, &ev.CameraID, &ev.Timestamp, &ev.EventClass,
			&ev.Confidence, &ev.LoudnessDB, &ev.DurationSec, &ev.Transcript,
			&ev.ClipPath, &meta, &ev.CameraName); err != nil {
			continue
		}
		if len(meta) > 0 {
			_ = decodeJSON(meta, &ev.Metadata)
		}
		out = append(out, ev)
	}
	return out, total, rows.Err()
}

// Stats возвращает сводку по звуку: сколько камер со звуком и событий за сутки.
func (r *AudioRepo) Stats(ctx context.Context) (camerasWithAudio int, events24h int, err error) {
	err = r.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM audio_settings WHERE has_microphone = true),
		       (SELECT count(*) FROM audio_events WHERE timestamp > now() - interval '1 day')
	`).Scan(&camerasWithAudio, &events24h)
	return camerasWithAudio, events24h, err
}

// Убеждаемся, что strings используется (для нормализации кодека).
var _ = strings.ToLower
