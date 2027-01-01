package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// DetectionSettingsRepo — хранение настроек детекции и настроек сервера.
type DetectionSettingsRepo struct {
	db *pgxpool.Pool
}

func NewDetectionSettingsRepo(db *pgxpool.Pool) *DetectionSettingsRepo {
	return &DetectionSettingsRepo{db: db}
}

// Get возвращает настройки камеры. Если их ещё нет — создаёт значения по умолчанию.
func (r *DetectionSettingsRepo) Get(ctx context.Context, cameraID uuid.UUID) (*domain.DetectionSettings, error) {
	const q = `
		INSERT INTO detection_settings (camera_id)
		VALUES ($1)
		ON CONFLICT (camera_id) DO UPDATE SET camera_id = EXCLUDED.camera_id
		RETURNING camera_id, enabled, object_classes, min_confidence, detect_types,
		          zone, ignore_zones, line, line_direction, save_snapshots, record_mode,
		          prebuffer_sec, postbuffer_sec, cooldown_sec,
		          plate_zone, plate_min_length, plate_max_length, plate_pattern,
		          plate_min_confidence, plate_source, detect_source,
		          min_object_area, max_object_area, max_aspect_ratio, static_seconds,
		          abandoned_seconds, abandoned_classes,
		          face_min_confidence, face_requires_person, class_thresholds,
		          vehicle_attributes, speed, updated_at`

	var s domain.DetectionSettings
	var zoneRaw, ignoreZonesRaw, lineRaw, plateZoneRaw, classThresholdsRaw, speedRaw []byte
	err := r.db.QueryRow(ctx, q, cameraID).Scan(
		&s.CameraID, &s.Enabled, &s.ObjectClasses, &s.MinConfidence, &s.DetectTypes,
		&zoneRaw, &ignoreZonesRaw, &lineRaw, &s.LineDirection, &s.SaveSnapshots, &s.RecordMode,
		&s.PrebufferSec, &s.PostbufferSec, &s.CooldownSec,
		&plateZoneRaw, &s.PlateMinLength, &s.PlateMaxLength, &s.PlatePattern,
		&s.PlateMinConfidence, &s.PlateSource, &s.DetectSource,
		&s.MinObjectArea, &s.MaxObjectArea, &s.MaxAspectRatio, &s.StaticSeconds,
		&s.AbandonedSeconds, &s.AbandonedClasses,
		&s.FaceMinConfidence, &s.FaceRequiresPerson, &classThresholdsRaw,
		&s.VehicleAttributes, &speedRaw, &s.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("get detection settings: %w", err)
	}

	s.Zone = decodePoints(zoneRaw)
	s.IgnoreZones = decodePolygons(ignoreZonesRaw)
	s.Line = decodePoints(lineRaw)
	s.PlateZone = decodePoints(plateZoneRaw)
	s.ClassThresholds = decodeThresholds(classThresholdsRaw)
	s.Speed = decodeSpeed(speedRaw)
	return &s, nil
}

// GetIfExists возвращает настройки только если запись уже есть (без создания).
// Используется детектором, чтобы не плодить строки на каждый кадр.
func (r *DetectionSettingsRepo) GetIfExists(ctx context.Context, cameraID uuid.UUID) (*domain.DetectionSettings, error) {
	const q = `
		SELECT camera_id, enabled, object_classes, min_confidence, detect_types,
		       zone, ignore_zones, line, line_direction, save_snapshots, record_mode,
		       prebuffer_sec, postbuffer_sec, cooldown_sec,
		       plate_zone, plate_min_length, plate_max_length, plate_pattern,
		       plate_min_confidence, plate_source, detect_source,
		       min_object_area, max_object_area, max_aspect_ratio, static_seconds,
		       abandoned_seconds, abandoned_classes,
			       face_min_confidence, face_requires_person, class_thresholds,
		       vehicle_attributes, speed, updated_at
		FROM detection_settings WHERE camera_id = $1`

	var s domain.DetectionSettings
	var zoneRaw, ignoreZonesRaw, lineRaw, plateZoneRaw, classThresholdsRaw, speedRaw []byte
	err := r.db.QueryRow(ctx, q, cameraID).Scan(
		&s.CameraID, &s.Enabled, &s.ObjectClasses, &s.MinConfidence, &s.DetectTypes,
		&zoneRaw, &ignoreZonesRaw, &lineRaw, &s.LineDirection, &s.SaveSnapshots, &s.RecordMode,
		&s.PrebufferSec, &s.PostbufferSec, &s.CooldownSec,
		&plateZoneRaw, &s.PlateMinLength, &s.PlateMaxLength, &s.PlatePattern,
		&s.PlateMinConfidence, &s.PlateSource, &s.DetectSource,
		&s.MinObjectArea, &s.MaxObjectArea, &s.MaxAspectRatio, &s.StaticSeconds,
		&s.AbandonedSeconds, &s.AbandonedClasses,
		&s.FaceMinConfidence, &s.FaceRequiresPerson, &classThresholdsRaw,
		&s.VehicleAttributes, &speedRaw, &s.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get detection settings: %w", err)
	}

	s.Zone = decodePoints(zoneRaw)
	s.IgnoreZones = decodePolygons(ignoreZonesRaw)
	s.Line = decodePoints(lineRaw)
	s.PlateZone = decodePoints(plateZoneRaw)
	s.ClassThresholds = decodeThresholds(classThresholdsRaw)
	s.Speed = decodeSpeed(speedRaw)
	return &s, nil
}

// ListEnabled возвращает настройки всех включённых камер.
// Нужно детектору, чтобы фильтровать объекты по настройкам.
func (r *DetectionSettingsRepo) ListEnabled(ctx context.Context) ([]domain.DetectionSettings, error) {
	return r.listSettings(ctx, `WHERE d.enabled = true`)
}

// ListRecording возвращает настройки камер, которым нужна запись видео.
//
// Отдельный запрос, а не ListEnabled, потому что запись и детекция —
// разные переключатели. Камеру с выключенной детекцией ставят на
// непрерывную запись, когда видеоаналитика на ней не нужна или не тянет
// процессор; раньше такая камера в интерфейсе показывала «всегда», а в
// архиве было пусто — менеджер записи спрашивал только включённые для
// детекции камеры.
//
// Саму камеру всё-таки проверяем (cameras.enabled): у выключенной камеры
// нет потока, и попытка записи только засоряла бы журнал каждые пять
// минут.
func (r *DetectionSettingsRepo) ListRecording(ctx context.Context) ([]domain.DetectionSettings, error) {
	return r.listSettings(ctx, `
		JOIN cameras c ON c.id = d.camera_id
		WHERE d.record_mode IN ('always', 'event') AND c.enabled`)
}

// listSettings читает настройки по произвольному условию.
//
// Колонки везде с префиксом d: запрос с JOIN к cameras иначе неоднозначен
// — enabled и updated_at есть в обеих таблицах.
func (r *DetectionSettingsRepo) listSettings(ctx context.Context, filter string) ([]domain.DetectionSettings, error) {
	const selectCols = `
		SELECT d.camera_id, d.enabled, d.object_classes, d.min_confidence, d.detect_types,
		       d.zone, d.ignore_zones, d.line, d.line_direction, d.save_snapshots, d.record_mode,
		       d.prebuffer_sec, d.postbuffer_sec, d.cooldown_sec,
		       d.plate_zone, d.plate_min_length, d.plate_max_length, d.plate_pattern,
		       d.plate_min_confidence, d.plate_source, d.detect_source,
		       d.min_object_area, d.max_object_area, d.max_aspect_ratio, d.static_seconds,
		       d.abandoned_seconds, d.abandoned_classes,
		       d.face_min_confidence, d.face_requires_person, d.class_thresholds,
		       d.vehicle_attributes, d.speed, d.updated_at
		FROM detection_settings d `

	q := selectCols + filter

	rows, err := r.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list detection settings: %w", err)
	}
	defer rows.Close()

	var out []domain.DetectionSettings
	for rows.Next() {
		var s domain.DetectionSettings
		var zoneRaw, ignoreZonesRaw, lineRaw, plateZoneRaw, classThresholdsRaw, speedRaw []byte
		if err := rows.Scan(
			&s.CameraID, &s.Enabled, &s.ObjectClasses, &s.MinConfidence, &s.DetectTypes,
			&zoneRaw, &ignoreZonesRaw, &lineRaw, &s.LineDirection, &s.SaveSnapshots, &s.RecordMode,
			&s.PrebufferSec, &s.PostbufferSec, &s.CooldownSec,
			&plateZoneRaw, &s.PlateMinLength, &s.PlateMaxLength, &s.PlatePattern,
			&s.PlateMinConfidence, &s.PlateSource, &s.DetectSource,
			&s.MinObjectArea, &s.MaxObjectArea, &s.MaxAspectRatio, &s.StaticSeconds,
			&s.AbandonedSeconds, &s.AbandonedClasses,
			&s.FaceMinConfidence, &s.FaceRequiresPerson, &classThresholdsRaw,
			&s.VehicleAttributes, &speedRaw, &s.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan detection settings: %w", err)
		}
		s.Zone = decodePoints(zoneRaw)
		s.IgnoreZones = decodePolygons(ignoreZonesRaw)
		s.Line = decodePoints(lineRaw)
		s.PlateZone = decodePoints(plateZoneRaw)
		s.ClassThresholds = decodeThresholds(classThresholdsRaw)
		s.Speed = decodeSpeed(speedRaw)
		out = append(out, s)
	}
	return out, rows.Err()
}

// Update применяет частичное обновление и возвращает итоговые настройки.
// Поля-указатели со значением nil означают «не менять».
func (r *DetectionSettingsRepo) Update(ctx context.Context, cameraID uuid.UUID, req domain.UpdateDetectionSettingsRequest) (*domain.DetectionSettings, error) {
	// Строка гарантируется до UPDATE, а не создаётся им самим.
	//
	// Раньше это был один INSERT ... ON CONFLICT DO UPDATE: на камере без
	// строки он создавал её из одного camera_id, и переданные значения
	// терялись без ошибки (на живом стенде: ответ {"enabled":false} сразу
	// после запроса {"enabled":true}). Два шага в одной транзакции дают
	// ровно то, что обещал PATCH: «не переданное» остаётся прежним,
	// «переданное» применяется и на свежей строке.
	//
	// Транзакция — это ещё и атомарность: если обновление не удастся
	// (отменили запрос, порвалась связь), строка с умолчаниями не останется
	// в базе вместо присланных значений.
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("update detection settings: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		INSERT INTO detection_settings (camera_id) VALUES ($1)
		ON CONFLICT (camera_id) DO NOTHING`, cameraID); err != nil {
		return nil, fmt.Errorf("update detection settings: %w", err)
	}

	// COALESCE: если параметр NULL — оставляем текущее значение.
	const q = `
		UPDATE detection_settings SET
			enabled        = COALESCE($2, detection_settings.enabled),
			object_classes = COALESCE($3, detection_settings.object_classes),
			min_confidence = COALESCE($4, detection_settings.min_confidence),
			detect_types   = COALESCE($5, detection_settings.detect_types),
			zone           = COALESCE($6::jsonb, detection_settings.zone),
			ignore_zones   = COALESCE($26::jsonb, detection_settings.ignore_zones),
			line           = COALESCE($7::jsonb, detection_settings.line),
			line_direction = COALESCE($8, detection_settings.line_direction),
			save_snapshots = COALESCE($9, detection_settings.save_snapshots),
			record_mode    = COALESCE($10, detection_settings.record_mode),
			prebuffer_sec  = COALESCE($11, detection_settings.prebuffer_sec),
			postbuffer_sec = COALESCE($12, detection_settings.postbuffer_sec),
			cooldown_sec   = COALESCE($13, detection_settings.cooldown_sec),
			plate_zone          = COALESCE($14::jsonb, detection_settings.plate_zone),
			plate_min_length    = COALESCE($15, detection_settings.plate_min_length),
			plate_max_length    = COALESCE($16, detection_settings.plate_max_length),
			plate_pattern       = COALESCE($17, detection_settings.plate_pattern),
			plate_min_confidence = COALESCE($18, detection_settings.plate_min_confidence),
			plate_source         = COALESCE($27, detection_settings.plate_source),
			detect_source        = COALESCE($28, detection_settings.detect_source),
			min_object_area      = COALESCE($19, detection_settings.min_object_area),
			max_object_area      = COALESCE($20, detection_settings.max_object_area),
			max_aspect_ratio     = COALESCE($21, detection_settings.max_aspect_ratio),
			static_seconds       = COALESCE($22, detection_settings.static_seconds),
			face_min_confidence  = COALESCE($23, detection_settings.face_min_confidence),
			face_requires_person = COALESCE($24, detection_settings.face_requires_person),
			class_thresholds     = COALESCE($25::jsonb, detection_settings.class_thresholds),
			vehicle_attributes   = COALESCE($29, detection_settings.vehicle_attributes),
			abandoned_seconds    = COALESCE($30, detection_settings.abandoned_seconds),
			abandoned_classes    = COALESCE($31, detection_settings.abandoned_classes),
			speed                = COALESCE($32::jsonb, detection_settings.speed),
			updated_at     = now()
		WHERE camera_id = $1
		RETURNING camera_id, enabled, object_classes, min_confidence, detect_types,
		          zone, ignore_zones, line, line_direction, save_snapshots, record_mode,
		          prebuffer_sec, postbuffer_sec, cooldown_sec,
		          plate_zone, plate_min_length, plate_max_length, plate_pattern,
		          plate_min_confidence, plate_source, detect_source,
		          min_object_area, max_object_area, max_aspect_ratio, static_seconds,
		          abandoned_seconds, abandoned_classes,
		          face_min_confidence, face_requires_person, class_thresholds,
		          vehicle_attributes, speed, updated_at`

	var zoneJSON, ignoreZonesJSON, lineJSON, plateZoneJSON *string
	if req.Zone != nil {
		b, _ := json.Marshal(req.Zone)
		s := string(b)
		zoneJSON = &s
	}
	// nil — не менять, [] — очистить все чёрные зоны.
	if req.IgnoreZones != nil {
		b, _ := json.Marshal(req.IgnoreZones)
		s := string(b)
		ignoreZonesJSON = &s
	}
	if req.Line != nil {
		b, _ := json.Marshal(req.Line)
		s := string(b)
		lineJSON = &s
	}
	// Пустой массив — это осознанное «искать по всему кадру»,
	// поэтому nil (не передано) и [] (очистить) различаем.
	if req.PlateZone != nil {
		b, _ := json.Marshal(req.PlateZone)
		s := string(b)
		plateZoneJSON = &s
	}

	// Пороги по классам: nil — не трогать, {} — очистить.
	var classThresholdsJSON *string
	if req.ClassThresholds != nil {
		b, _ := json.Marshal(req.ClassThresholds)
		s := string(b)
		classThresholdsJSON = &s
	}

	// Калибровка скорости: nil — не трогать, {} — снять совсем.
	var speedJSON *string
	if req.Speed != nil {
		b, _ := json.Marshal(req.Speed)
		s := string(b)
		speedJSON = &s
	}

	var s domain.DetectionSettings
	var zoneRaw, ignoreZonesRaw, lineRaw, plateZoneRaw, classThresholdsRaw, speedRaw []byte
	err = tx.QueryRow(ctx, q,
		cameraID, req.Enabled, req.ObjectClasses, req.MinConfidence, req.DetectTypes,
		zoneJSON, lineJSON, req.LineDirection, req.SaveSnapshots, req.RecordMode,
		req.PrebufferSec, req.PostbufferSec, req.CooldownSec,
		plateZoneJSON, req.PlateMinLength, req.PlateMaxLength, req.PlatePattern,
		req.PlateMinConfidence,
		req.MinObjectArea, req.MaxObjectArea, req.MaxAspectRatio, req.StaticSeconds,
		req.FaceMinConfidence, req.FaceRequiresPerson, classThresholdsJSON, ignoreZonesJSON,
		req.PlateSource, req.DetectSource, req.VehicleAttributes,
		req.AbandonedSeconds, req.AbandonedClasses, speedJSON,
	).Scan(
		&s.CameraID, &s.Enabled, &s.ObjectClasses, &s.MinConfidence, &s.DetectTypes,
		&zoneRaw, &ignoreZonesRaw, &lineRaw, &s.LineDirection, &s.SaveSnapshots, &s.RecordMode,
		&s.PrebufferSec, &s.PostbufferSec, &s.CooldownSec,
		&plateZoneRaw, &s.PlateMinLength, &s.PlateMaxLength, &s.PlatePattern,
		&s.PlateMinConfidence, &s.PlateSource, &s.DetectSource,
		&s.MinObjectArea, &s.MaxObjectArea, &s.MaxAspectRatio, &s.StaticSeconds,
		&s.AbandonedSeconds, &s.AbandonedClasses,
		&s.FaceMinConfidence, &s.FaceRequiresPerson, &classThresholdsRaw,
		&s.VehicleAttributes, &speedRaw, &s.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update detection settings: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("update detection settings: %w", err)
	}

	s.Zone = decodePoints(zoneRaw)
	s.IgnoreZones = decodePolygons(ignoreZonesRaw)
	s.Line = decodePoints(lineRaw)
	s.PlateZone = decodePoints(plateZoneRaw)
	s.ClassThresholds = decodeThresholds(classThresholdsRaw)
	s.Speed = decodeSpeed(speedRaw)
	return &s, nil
}

// decodeSpeed разбирает калибровку оценки скорости из JSONB.
//
// Пустой объект — нормальное состояние «калибровки нет», а не ошибка:
// его возвращает колонка по умолчанию, и интерфейс ждёт от неё именно
// пустой объект, а не null.
func decodeSpeed(raw []byte) domain.SpeedSettings {
	var s domain.SpeedSettings
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			s = domain.SpeedSettings{}
		}
	}
	if s.LineA == nil {
		s.LineA = []domain.Point{}
	}
	if s.LineB == nil {
		s.LineB = []domain.Point{}
	}
	return s
}

// decodeThresholds разбирает пороги по классам из JSONB.
//
// Пустой объект возвращается как пустая карта, а не nil: интерфейс
// обращается к длине списка, а nil в JSON превратился бы в null.
func decodeThresholds(raw []byte) map[string]float64 {
	out := map[string]float64{}
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]float64{}
	}
	return out
}

// PlateSource сообщает, кто читает номера на этой камере: сервер, камера
// или оба.
//
// Отдельный лёгкий запрос, а не Get: менеджер камерных событий спрашивает
// его на каждое чтение номера, и тянуть ради одного поля всю строку
// настроек с полигонами незачем. Нет строки — значит настройки ещё не
// трогали, и работает поведение по умолчанию: читает наш OCR.
func (r *DetectionSettingsRepo) PlateSource(ctx context.Context, cameraID uuid.UUID) (string, error) {
	const q = `SELECT COALESCE(plate_source, 'server') FROM detection_settings WHERE camera_id = $1`
	var src string
	err := r.db.QueryRow(ctx, q, cameraID).Scan(&src)
	if errors.Is(err, pgx.ErrNoRows) {
		return "server", nil
	}
	if err != nil {
		return "", fmt.Errorf("plate source: %w", err)
	}
	return src, nil
}

// Delete удаляет настройки камеры (вызывается при удалении камеры).
func (r *DetectionSettingsRepo) Delete(ctx context.Context, cameraID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `DELETE FROM detection_settings WHERE camera_id = $1`, cameraID)
	return err
}

// --- Настройки сервера ---

// GetServerSettings читает глобальные настройки сервера.
func (r *DetectionSettingsRepo) GetServerSettings(ctx context.Context) (*domain.ServerSettings, error) {
	rows, err := r.db.Query(ctx, `SELECT key, value FROM server_settings`)
	if err != nil {
		return nil, fmt.Errorf("get server settings: %w", err)
	}
	defer rows.Close()

	out := &domain.ServerSettings{}
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, fmt.Errorf("scan server settings: %w", err)
		}
		if err := applySetting(out, key, raw); err != nil {
			return nil, err
		}
	}

	// Пороги по умолчанию подставляем, если оператор их не задавал:
	// без них проверки не сработали бы вовсе, и раздел выглядел бы
	// неработающим.
	applySystemDefaults(&out.Notifications.System)

	// То же для присмотра за Majestic: секция появилась позже самих
	// настроек, и у обновлённых установок она пуста. Без подстановки
	// присмотр оказался бы выключен с нулевым периодом проверки.
	applyMajesticDefaults(&out.Notifications.Majestic)

	// Настройки движков видеоаналитики: если раздел ещё не сохраняли,
	// отдаём значения по умолчанию. Пустая секция выглядела бы как «всё
	// выключено», хотя детекция в это время работает — на значениях,
	// заданных при установке.
	if out.Detection.UpdatedAt.IsZero() {
		out.Detection = domain.DefaultDetectionEngines()
	}

	return out, rows.Err()
}

// applySetting разбирает одну строку настроек в общий объект.
//
// Вынесено отдельной функцией, а не оставлено в цикле: порядок строк из
// базы не гарантирован, и разные ключи пишут в разные части одного
// объекта. Так это можно проверить тестом без базы данных.
func applySetting(out *domain.ServerSettings, key string, raw []byte) error {
	switch key {
	case "storage":
		if err := json.Unmarshal(raw, &out.Storage); err != nil {
			return fmt.Errorf("decode storage settings: %w", err)
		}
	case "snapshots":
		if err := json.Unmarshal(raw, &out.Snapshots); err != nil {
			return fmt.Errorf("decode snapshots settings: %w", err)
		}
	case "notifications":
		// Разбираем во временную структуру и переносим только Telegram:
		// в ключе notifications поля System нет (оно живёт отдельным
		// ключом), и прямая распаковка затирала бы уже прочитанные
		// системные настройки, если строки пришли в другом порядке.
		//
		// Max здесь тоже не переносим без проверки. Раньше MAX писался
		// в этот же ключ, а потом получил свой (notifications_max).
		// Порядок строк из базы не гарантирован, и безусловная запись
		// означала бы: если notifications пришёл последним, он затирал
		// свежие настройки MAX старыми — снаружи это выглядело как
		// «настройки MAX сами пропали». Поэтому старый вариант
		// принимается только тогда, когда отдельного ключа ещё нет.
		var loaded struct {
			Telegram domain.TelegramConfig `json:"telegram"`
			Max      domain.MaxConfig      `json:"max"`
		}
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return fmt.Errorf("decode notifications settings: %w", err)
		}
		out.Notifications.Telegram = loaded.Telegram
		if loaded.Max.BotToken != "" && out.Notifications.Max.BotToken == "" {
			out.Notifications.Max = loaded.Max
		}
	case "notifications_max":
		// Канал MAX лежит отдельным ключом: у него свои токен и chat_id,
		// а общие правила отбора событий совпадают с Telegram.
		if err := json.Unmarshal(raw, &out.Notifications.Max); err != nil {
			return fmt.Errorf("decode max settings: %w", err)
		}
	case "notifications_push":
		// Push тоже отдельным ключом: страница настроек у него своя, и
		// сохранение настроек Telegram не должно его затирать.
		if err := json.Unmarshal(raw, &out.Notifications.Push); err != nil {
			return fmt.Errorf("decode push settings: %w", err)
		}
	case "notifications_system":
		// Системные уведомления тоже отдельным ключом: у них свои
		// пороги, а каналы доставки общие с Telegram и MAX.
		if err := json.Unmarshal(raw, &out.Notifications.System); err != nil {
			return fmt.Errorf("decode system notification settings: %w", err)
		}
	case "majestic_watch":
		// Присмотр за Majestic: у него свои пороги и своё включение,
		// потому что он не только сообщает, но и действует на камеру.
		if err := json.Unmarshal(raw, &out.Notifications.Majestic); err != nil {
			return fmt.Errorf("decode majestic watch settings: %w", err)
		}
	case "updates":
		// Источник обновлений. Разбираем во временную структуру с полем
		// token: в domain.UpdateSettings токена нет по тегам (json:"-"),
		// и прямая распаковка его бы потеряла.
		var loaded struct {
			RepoURL string `json:"repo_url"`
			Branch  string `json:"branch"`
			Token   string `json:"token"`
		}
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return fmt.Errorf("decode update settings: %w", err)
		}
		out.Updates = domain.UpdateSettings{
			RepoURL:  loaded.RepoURL,
			Branch:   loaded.Branch,
			Token:    loaded.Token,
			TokenSet: loaded.Token != "",
		}
	case "detection":
		// Настройки движков видеоаналитики. Эту же строку читает сам
		// детектор: он берёт её напрямую из таблицы, а не через этот
		// репозиторий (см. ai-detector/detection_engines.py).
		if err := json.Unmarshal(raw, &out.Detection); err != nil {
			return fmt.Errorf("decode detection engines settings: %w", err)
		}
	case "detection_runtime":
		// Отчёт детектора о том, что он поднял на самом деле. Пишет его
		// только детектор, читает интерфейс.
		var loaded domain.DetectionRuntimeStatus
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return fmt.Errorf("decode detection runtime status: %w", err)
		}
		out.DetectionRuntime = &loaded
	}
	return nil
}

// applySystemDefaults заполняет незаданные пороги значениями по умолчанию.
//
// Нулевой порог означает «проверка выключена», поэтому просто подставить
// значения нельзя — иначе оператор не смог бы отключить отдельную
// проверку. Исключение — первая настройка: если объект пуст целиком,
// значит раздел ещё не сохраняли, и нужны все значения по умолчанию.
func applySystemDefaults(cfg *domain.SystemConfig) {
	if cfg.Thresholds == (domain.SystemThresholds{}) {
		cfg.Thresholds = domain.DefaultSystemThresholds()
	}
}

// applyMajesticDefaults заполняет незаданные настройки присмотра.
//
// Признак «секцию ещё не сохраняли» — нулевой период проверки: осмысленно
// нулевым он быть не может, а выключенность задаётся полем Enabled.
func applyMajesticDefaults(cfg *domain.MajesticWatchConfig) {
	if cfg.CheckSeconds <= 0 {
		*cfg = domain.DefaultMajesticWatchConfig()
		return
	}
	def := domain.DefaultMajesticWatchConfig()
	if cfg.RestartThreshold <= 0 {
		cfg.RestartThreshold = def.RestartThreshold
	}
	if cfg.WindowHours <= 0 {
		cfg.WindowHours = def.WindowHours
	}
	if cfg.RestartCooldownSeconds <= 0 {
		cfg.RestartCooldownSeconds = def.RestartCooldownSeconds
	}
}

// UpdateDetectionEngines сохраняет настройки движков видеоаналитики.
//
// Отдельным ключом и отдельным методом, как каналы уведомлений: страница
// настроек у детекции своя, и сохранение настроек сервера не должно её
// затирать. Ключ читает ещё и сам детектор — уже без участия бэкенда.
func (r *DetectionSettingsRepo) UpdateDetectionEngines(ctx context.Context, cfg domain.DetectionEnginesSettings) error {
	cfg.UpdatedAt = time.Now()
	b, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("собрать настройки движков: %w", err)
	}
	_, err = r.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		"detection", string(b))
	if err != nil {
		return fmt.Errorf("сохранить настройки движков: %w", err)
	}
	return nil
}

// SetDetectionRuntime записывает отчёт детектора о своём состоянии.
//
// Пишет его сам детектор при запуске: на каком устройстве он считает и какие
// модели поднял. Хранится в базе, потому что детектор и бэкенд — разные
// процессы, и другого канала сообщить о себе у детектора нет.
func (r *DetectionSettingsRepo) SetDetectionRuntime(ctx context.Context, st domain.DetectionRuntimeStatus) error {
	b, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("собрать отчёт детектора: %w", err)
	}
	_, err = r.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		"detection_runtime", string(b))
	if err != nil {
		return fmt.Errorf("сохранить отчёт детектора: %w", err)
	}
	return nil
}

// UpdateMaxSettings сохраняет настройки канала MAX.
//
// Отдельный ключ (notifications_max) и отдельный метод: пока MAX лежал в
// общей строке notifications, сохранение Telegram записывало туда пустые
// поля MAX, и настройки мессенджера пропадали из интерфейса.
func (r *DetectionSettingsRepo) UpdateMaxSettings(ctx context.Context, cfg domain.MaxConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("собрать настройки MAX: %w", err)
	}
	_, err = r.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		"notifications_max", string(b))
	if err != nil {
		return fmt.Errorf("сохранить настройки MAX: %w", err)
	}
	return nil
}

// UpdatePushSettings сохраняет настройки канала push.
//
// Отдельным ключом и отдельным методом: страница настроек у канала своя, и
// сохранение настроек Telegram не должно его затирать. По той же причине свои
// значения отдельно держат каналы MAX и системные уведомления.
func (r *DetectionSettingsRepo) UpdatePushSettings(ctx context.Context, cfg domain.PushConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("собрать настройки push: %w", err)
	}
	_, err = r.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		"notifications_push", string(b))
	if err != nil {
		return fmt.Errorf("сохранить настройки push: %w", err)
	}
	return nil
}

// UpdateServerSettings сохраняет переданные секции настроек.
//
// Каждый канал уведомлений пишется своим ключом: так сохранение одной
// страницы интерфейса не затирает поля другой. В ключ notifications идёт
// только Telegram, MAX — в notifications_max, push — в notifications_push.
func (r *DetectionSettingsRepo) UpdateServerSettings(ctx context.Context, req domain.UpdateServerSettingsRequest) (*domain.ServerSettings, error) {
	save := func(key string, val any) error {
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		_, err = r.db.Exec(ctx, `
			INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2::jsonb, now())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
			key, string(b))
		return err
	}

	if req.Storage != nil {
		if err := save("storage", req.Storage); err != nil {
			return nil, fmt.Errorf("save storage settings: %w", err)
		}
	}
	if req.Snapshots != nil {
		if err := save("snapshots", req.Snapshots); err != nil {
			return nil, fmt.Errorf("save snapshots settings: %w", err)
		}
	}
	if req.Notifications != nil {
		// В ключ notifications пишем ТОЛЬКО Telegram. MAX хранится
		// отдельным ключом (см. UpdateMaxSettings): пока оба канала
		// лежали в одной строке, сохранение одного затирало другой —
		// в запросе с настройками Telegram поля MAX оставались пустыми,
		// и настройки MAX «сами пропадали».
		telegram := struct {
			Telegram domain.TelegramConfig `json:"telegram"`
		}{Telegram: req.Notifications.Telegram}
		if err := save("notifications", telegram); err != nil {
			return nil, fmt.Errorf("save notifications settings: %w", err)
		}
	}
	if req.System != nil {
		// Системные настройки — отдельным ключом: они не относятся к
		// каналам, а каналы доставки берутся из настроек Telegram и MAX.
		if err := save("notifications_system", req.System); err != nil {
			return nil, fmt.Errorf("save system notification settings: %w", err)
		}
	}
	if req.Majestic != nil {
		// Присмотр за Majestic — своим ключом: он не только сообщает,
		// но и действует на камеру, и выключается отдельно от уведомлений.
		if err := save("majestic_watch", req.Majestic); err != nil {
			return nil, fmt.Errorf("save majestic watch settings: %w", err)
		}
	}
	if req.Updates != nil {
		if err := r.saveUpdateSettings(ctx, req.Updates); err != nil {
			return nil, err
		}
	}
	return r.GetServerSettings(ctx)
}

// saveUpdateSettings сохраняет секцию обновлений, не теряя заданный токен.
//
// Отдельная функция нужна потому, что токен интерфейс не получает и не
// присылает обратно: если сохранять секцию целиком, любое изменение
// адреса репозитория стирало бы токен, и приватный репозиторий переставал
// бы обновляться без всякого сообщения об ошибке со стороны оператора.
func (r *DetectionSettingsRepo) saveUpdateSettings(ctx context.Context, req *domain.UpdateSettingsRequest) error {
	var current []byte
	err := r.db.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = 'updates'`).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read update settings: %w", err)
	}

	var stored struct {
		RepoURL string `json:"repo_url"`
		Branch  string `json:"branch"`
		Token   string `json:"token"`
	}
	if len(current) > 0 {
		if err := json.Unmarshal(current, &stored); err != nil {
			return fmt.Errorf("decode update settings: %w", err)
		}
	}

	stored.RepoURL = req.RepoURL
	stored.Branch = req.Branch
	if req.Token != nil {
		// Пустая строка — оператор убрал токен (репозиторий стал публичным
		// или токен отозван). Отсутствие поля — токен оставить как есть.
		stored.Token = strings.TrimSpace(*req.Token)
	}

	body, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if _, err := r.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ('updates', $1::jsonb, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		string(body)); err != nil {
		return fmt.Errorf("save update settings: %w", err)
	}
	return nil
}

// decodePoints разбирает JSON-массив точек; при ошибке возвращает пустой срез,
// чтобы некорректные данные не роняли обработку кадра.
func decodePoints(raw []byte) []domain.Point {
	if len(raw) == 0 {
		return []domain.Point{}
	}
	var pts []domain.Point
	if err := json.Unmarshal(raw, &pts); err != nil {
		return []domain.Point{}
	}
	if pts == nil {
		return []domain.Point{}
	}
	return pts
}

// decodePolygons разбирает массив полигонов (зоны игнорирования).
//
// Пустой массив возвращается как пустой срез, а не nil: интерфейс
// обращается к длине списка, и nil в JSON превратился бы в null.
func decodePolygons(raw []byte) [][]domain.Point {
	out := [][]domain.Point{}
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return [][]domain.Point{}
	}
	if out == nil {
		return [][]domain.Point{}
	}
	return out
}
