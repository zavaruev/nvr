package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// SecurityRepo — зоны, режимы и журнал переключений охраны.
//
// Отдельный репозиторий, а не часть камер: у охраны своя жизнь — режимы
// переключаются, зоны правятся, журнал растёт, — и смешивать это с
// настройками камер значит получить класс, который меняется по любому поводу.
type SecurityRepo struct {
	db *pgxpool.Pool
}

func NewSecurityRepo(db *pgxpool.Pool) *SecurityRepo {
	return &SecurityRepo{db: db}
}

// State возвращает текущее состояние охраны.
func (r *SecurityRepo) State(ctx context.Context) (domain.SecurityState, error) {
	var s domain.SecurityState
	err := r.db.QueryRow(ctx, `
		SELECT mode_code, changed_at, changed_by, reason
		FROM security_state WHERE id = 1`).
		Scan(&s.ModeCode, &s.ChangedAt, &s.ChangedBy, &s.Reason)
	if err != nil {
		return domain.SecurityState{}, err
	}
	return s, nil
}

// SetState переключает режим и пишет запись в журнал.
//
// Одна транзакция: состояние и журнал — две стороны одного факта. Если
// записать только состояние, на вопрос «кто это сделал» ответа не будет.
func (r *SecurityRepo) SetState(ctx context.Context, code, by, reason string) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous string
	if err := tx.QueryRow(ctx,
		`SELECT mode_code FROM security_state WHERE id = 1 FOR UPDATE`).
		Scan(&previous); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE security_state
		SET mode_code = $1, changed_at = now(), changed_by = $2, reason = $3
		WHERE id = 1`, code, by, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO security_mode_log (mode_code, previous, changed_by, reason)
		VALUES ($1, $2, $3, $4)`, code, previous, by, reason); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Modes возвращает все режимы: системные первыми, пользовательские по имени.
func (r *SecurityRepo) Modes(ctx context.Context) ([]domain.SecurityMode, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, code, name, zone_ids, sources, level, system, created_at
		FROM security_modes
		ORDER BY system DESC,
		         CASE code WHEN 'disarmed' THEN 0 WHEN 'perimeter' THEN 1
		                   WHEN 'full' THEN 2 ELSE 3 END,
		         name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecurityMode, 0, 8)
	for rows.Next() {
		var m domain.SecurityMode
		if err := rows.Scan(&m.ID, &m.Code, &m.Name, &m.ZoneIDs, &m.Sources,
			&m.Level, &m.System, &m.CreatedAt); err != nil {
			return nil, err
		}
		if m.ZoneIDs == nil {
			m.ZoneIDs = []uuid.UUID{}
		}
		if m.Sources == nil {
			m.Sources = []string{}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ModeByCode возвращает режим по коду.
func (r *SecurityRepo) ModeByCode(ctx context.Context, code string) (domain.SecurityMode, error) {
	var m domain.SecurityMode
	err := r.db.QueryRow(ctx, `
		SELECT id, code, name, zone_ids, sources, level, system, created_at
		FROM security_modes WHERE code = $1`, code).
		Scan(&m.ID, &m.Code, &m.Name, &m.ZoneIDs, &m.Sources, &m.Level,
			&m.System, &m.CreatedAt)
	if err != nil {
		return domain.SecurityMode{}, err
	}
	return m, nil
}

// UpsertMode создаёт или обновляет пользовательский режим.
//
// Системные режимы правятся только в части зон и уровня: их код и признак
// system не трогаем, иначе проверки в подсистемах перестанут находить
// «disarmed».
func (r *SecurityRepo) UpsertMode(ctx context.Context, code string, req domain.SecurityModeRequest) (domain.SecurityMode, error) {
	if strings.TrimSpace(code) == "" {
		return domain.SecurityMode{}, fmt.Errorf("пустой код режима")
	}

	existing, err := r.ModeByCode(ctx, code)
	if err != nil && err != pgx.ErrNoRows {
		return domain.SecurityMode{}, err
	}

	zones := req.ZoneIDs
	if zones == nil {
		zones = []uuid.UUID{}
	}
	sources := req.Sources
	if len(sources) == 0 {
		sources = []string{"detection"}
	}
	level := req.Level
	if level == "" {
		level = domain.SecurityLevelNotify
	}

	if existing.ID == uuid.Nil {
		_, err = r.db.Exec(ctx, `
			INSERT INTO security_modes (code, name, zone_ids, sources, level, system)
			VALUES ($1, $2, $3, $4, $5, false)`,
			code, strings.TrimSpace(req.Name), zones, sources, level)
	} else {
		// Системный режим: меняем только зоны, источники и уровень.
		_, err = r.db.Exec(ctx, `
			UPDATE security_modes
			SET name = CASE WHEN system THEN name ELSE $2 END,
			    zone_ids = $3, sources = $4, level = $5
			WHERE code = $1`,
			code, strings.TrimSpace(req.Name), zones, sources, level)
	}
	if err != nil {
		return domain.SecurityMode{}, err
	}
	return r.ModeByCode(ctx, code)
}

// DeleteMode удаляет пользовательский режим.
//
// Системный режим удалить нельзя, текущий — тоже: иначе состояние охраны
// ссылалось бы на несуществующий код и все проверки «под охраной?» давали
// бы ложь без единой ошибки.
func (r *SecurityRepo) DeleteMode(ctx context.Context, code string) error {
	var system bool
	if err := r.db.QueryRow(ctx,
		`SELECT system FROM security_modes WHERE code = $1`, code).Scan(&system); err != nil {
		if err == pgx.ErrNoRows {
			return fmt.Errorf("режим не найден")
		}
		return err
	}
	if system {
		return fmt.Errorf("системный режим удалить нельзя")
	}

	var current string
	if err := r.db.QueryRow(ctx,
		`SELECT mode_code FROM security_state WHERE id = 1`).Scan(&current); err != nil {
		return err
	}
	if current == code {
		return fmt.Errorf("режим включён сейчас — сначала переключитесь на другой")
	}

	_, err := r.db.Exec(ctx, `DELETE FROM security_modes WHERE code = $1`, code)
	return err
}

// Zones возвращает зоны: активные первыми.
func (r *SecurityRepo) Zones(ctx context.Context) ([]domain.SecurityZone, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, name, perimeter, description, camera_ids, controller_ids,
		       active, created_at
		FROM security_zones ORDER BY active DESC, perimeter DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecurityZone, 0, 8)
	for rows.Next() {
		var z domain.SecurityZone
		if err := rows.Scan(&z.ID, &z.Name, &z.Perimeter, &z.Description,
			&z.CameraIDs, &z.ControllerIDs, &z.Active, &z.CreatedAt); err != nil {
			return nil, err
		}
		if z.CameraIDs == nil {
			z.CameraIDs = []uuid.UUID{}
		}
		if z.ControllerIDs == nil {
			z.ControllerIDs = []uuid.UUID{}
		}
		out = append(out, z)
	}
	return out, rows.Err()
}

// UpsertZone создаёт зону или обновляет существующую.
func (r *SecurityRepo) UpsertZone(ctx context.Context, id uuid.UUID, req domain.SecurityZoneRequest) (domain.SecurityZone, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return domain.SecurityZone{}, fmt.Errorf("у зоны должно быть название")
	}
	perimeter := false
	if req.Perimeter != nil {
		perimeter = *req.Perimeter
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}
	cameras := req.CameraIDs
	if cameras == nil {
		cameras = []uuid.UUID{}
	}
	controllers := req.ControllerIDs
	if controllers == nil {
		controllers = []uuid.UUID{}
	}

	if id == uuid.Nil {
		err := r.db.QueryRow(ctx, `
			INSERT INTO security_zones
				(name, perimeter, description, camera_ids, controller_ids, active)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id`,
			name, perimeter, strings.TrimSpace(req.Description), cameras,
			controllers, active).Scan(&id)
		if err != nil {
			return domain.SecurityZone{}, err
		}
	} else {
		if _, err := r.db.Exec(ctx, `
			UPDATE security_zones
			SET name = $2, perimeter = $3, description = $4,
			    camera_ids = $5, controller_ids = $6, active = $7
			WHERE id = $1`,
			id, name, perimeter, strings.TrimSpace(req.Description), cameras,
			controllers, active); err != nil {
			return domain.SecurityZone{}, err
		}
	}

	return r.zoneByID(ctx, id)
}

func (r *SecurityRepo) zoneByID(ctx context.Context, id uuid.UUID) (domain.SecurityZone, error) {
	var z domain.SecurityZone
	err := r.db.QueryRow(ctx, `
		SELECT id, name, perimeter, description, camera_ids, controller_ids,
		       active, created_at
		FROM security_zones WHERE id = $1`, id).
		Scan(&z.ID, &z.Name, &z.Perimeter, &z.Description, &z.CameraIDs,
			&z.ControllerIDs, &z.Active, &z.CreatedAt)
	if err != nil {
		return domain.SecurityZone{}, err
	}
	if z.CameraIDs == nil {
		z.CameraIDs = []uuid.UUID{}
	}
	if z.ControllerIDs == nil {
		z.ControllerIDs = []uuid.UUID{}
	}
	return z, nil
}

// DeleteZone удаляет зону и убирает её из всех режимов.
//
// Ссылки в режимах чистим здесь, а не каскадом: массив uuid[] внешних
// ключей не имеет, и без этого режим ссылался бы на удалённую зону.
func (r *SecurityRepo) DeleteZone(ctx context.Context, id uuid.UUID) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE security_modes
		SET zone_ids = array_remove(zone_ids, $1)
		WHERE $1 = ANY(zone_ids)`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM security_zones WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Log возвращает журнал переключений (свежие первыми).
func (r *SecurityRepo) Log(ctx context.Context, limit int) ([]domain.SecurityModeLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	// Имя подставляем из справочника пользователей: в записи лежит
	// «user:<uuid>», а журнал читает человек. Расписание и система пишут
	// строкой без префикса — для них имени нет, и это нормально.
	rows, err := r.db.Query(ctx, `
		SELECT l.id, l.mode_code, l.previous, l.changed_by, l.reason, l.changed_at,
		       COALESCE(u.username, '')
		FROM security_mode_log l
		LEFT JOIN users u ON l.changed_by = 'user:' || u.id::text
		ORDER BY l.changed_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecurityModeLog, 0, limit)
	for rows.Next() {
		var l domain.SecurityModeLog
		if err := rows.Scan(&l.ID, &l.ModeCode, &l.Previous, &l.ChangedBy,
			&l.Reason, &l.ChangedAt, &l.ChangedByName); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Schedules возвращает интервалы расписания: активные первыми, по приоритету.
func (r *SecurityRepo) Schedules(ctx context.Context) ([]domain.SecuritySchedule, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, mode_code, weekdays, to_char(start_time, 'HH24:MI'),
		       to_char(end_time, 'HH24:MI'), priority, active, created_at,
		       COALESCE((SELECT array_agg(to_char(d, 'YYYY-MM-DD'))
		                 FROM unnest(except_dates) AS d), '{}')
		FROM security_schedules
		ORDER BY active DESC, priority DESC, start_time`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.SecuritySchedule, 0, 8)
	for rows.Next() {
		var s domain.SecuritySchedule
		var dates []string
		if err := rows.Scan(&s.ID, &s.ModeCode, &s.Weekdays, &s.StartTime,
			&s.EndTime, &s.Priority, &s.Active, &s.CreatedAt,
			&dates); err != nil {
			return nil, err
		}
		s.ExceptDates = dates
		if s.ExceptDates == nil {
			s.ExceptDates = []string{}
		}
		if s.Weekdays == nil {
			s.Weekdays = []int{}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UpsertSchedule создаёт или обновляет интервал расписания.
func (r *SecurityRepo) UpsertSchedule(ctx context.Context, id uuid.UUID, req domain.SecurityScheduleRequest, startTime, endTime string) (domain.SecuritySchedule, error) {
	weekdays := req.Weekdays
	if weekdays == nil {
		weekdays = []int{}
	}
	dates := req.ExceptDates
	if dates == nil {
		dates = []string{}
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}

	if id == uuid.Nil {
		err := r.db.QueryRow(ctx, `
			INSERT INTO security_schedules
				(mode_code, weekdays, start_time, end_time, except_dates,
				 priority, active)
			VALUES ($1, $2, $3::time, $4::time, $5::date[], $6, $7)
			RETURNING id`,
			req.ModeCode, weekdays, startTime, endTime, dates,
			req.Priority, active).Scan(&id)
		if err != nil {
			return domain.SecuritySchedule{}, err
		}
	} else {
		if _, err := r.db.Exec(ctx, `
			UPDATE security_schedules
			SET mode_code = $2, weekdays = $3, start_time = $4::time,
			    end_time = $5::time, except_dates = $6::date[],
			    priority = $7, active = $8
			WHERE id = $1`,
			id, req.ModeCode, weekdays, startTime, endTime, dates,
			req.Priority, active); err != nil {
			return domain.SecuritySchedule{}, err
		}
	}

	return r.scheduleByID(ctx, id)
}

func (r *SecurityRepo) scheduleByID(ctx context.Context, id uuid.UUID) (domain.SecuritySchedule, error) {
	var s domain.SecuritySchedule
	var dates []string
	err := r.db.QueryRow(ctx, `
		SELECT id, mode_code, weekdays, to_char(start_time, 'HH24:MI'),
		       to_char(end_time, 'HH24:MI'), priority, active, created_at,
		       COALESCE((SELECT array_agg(to_char(d, 'YYYY-MM-DD'))
		                 FROM unnest(except_dates) AS d), '{}')
		FROM security_schedules WHERE id = $1`, id).
		Scan(&s.ID, &s.ModeCode, &s.Weekdays, &s.StartTime, &s.EndTime,
			&s.Priority, &s.Active, &s.CreatedAt, &dates)
	if err != nil {
		return domain.SecuritySchedule{}, err
	}
	s.ExceptDates = dates
	if s.ExceptDates == nil {
		s.ExceptDates = []string{}
	}
	if s.Weekdays == nil {
		s.Weekdays = []int{}
	}
	return s, nil
}

// DeleteSchedule удаляет интервал.
func (r *SecurityRepo) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	_, err := r.db.Exec(ctx, `DELETE FROM security_schedules WHERE id = $1`, id)
	return err
}
