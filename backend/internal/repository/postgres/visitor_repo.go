package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// visitorCrossingFilter — условие «это пересечение линии».
//
// Признак живёт в metadata, потому что событие пересечения — обычная детекция
// объекта с пометкой направления: отдельной таблицы под него нет, и заводить
// её значило бы дублировать всё, что уже есть у события (снимок, время,
// привязки). Условие вынесено в константу, чтобы подсчёт и список событий не
// разошлись в трактовке.
const visitorCrossingFilter = `metadata ? 'crossing'`

// VisitorSeries считает пересечения линии по интервалам за период.
//
// Считается в базе, а не в Go: за месяц по нескольким камерам строк бывают
// сотни тысяч, и выгружать их целиком ради графика нельзя.
//
// group — 'hour' или 'day'; значение подставляется в date_trunc, поэтому
// проверять его обязан вызывающий (см. service.VisitorStats).
//
// zoneName — часовой пояс сервера. Без него date_trunc режет сутки по UTC, и
// на графике «сегодня» первые три часа ночи московского времени оказались бы
// вчерашним днём — цифры не сошлись бы с тем, что видит оператор.
//
// objectClass ограничивает подсчёт одним классом (обычно person). Пустая
// строка означает «все классы»: так на камере с линией на проезжей части
// можно посчитать и машины.
//
// allowed — камеры, доступные пользователю. nil означает «все»: так guard
// отдаёт полный доступ, и отдельная ветка запроса для этого не нужна.
func (r *EventRepo) VisitorSeries(ctx context.Context, allowed []uuid.UUID,
	since, until time.Time, group, zoneName, objectClass string) ([]domain.VisitorPoint, error) {
	rows, err := r.db.Query(ctx, `
		SELECT to_char(date_trunc($5, timestamp AT TIME ZONE $6),
		               'YYYY-MM-DD"T"HH24:00:00') AS bucket,
		       COUNT(*) FILTER (WHERE metadata->>'crossing' = 'forward'),
		       COUNT(*) FILTER (WHERE metadata->>'crossing' = 'backward')
		FROM detection_events
		WHERE timestamp >= $1 AND timestamp < $2
		  AND `+visitorCrossingFilter+`
		  AND ($3 = '' OR object_class = $3)
		  AND ($4::uuid[] IS NULL OR camera_id = ANY($4))
		GROUP BY 1
		ORDER BY 1
	`, since, until, objectClass, allowed, group, zoneName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.VisitorPoint, 0, 24)
	for rows.Next() {
		var p domain.VisitorPoint
		if err := rows.Scan(&p.At, &p.Entered, &p.Exited); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// VisitorByCamera считает пересечения линии по камерам за период.
//
// Отдельно от VisitorSeries, потому что сводка нужна другой формы: не «сколько
// было в 14 часов», а «сколько прошло через каждую камеру». Один запрос вместо
// N запросов по камерам: на тридцати камерах разница заметна.
//
// Камеры без настроенной линии попадают в ответ с enabled_line = false и
// нулями — оператору нужно видеть, что подсчёт не включён, а не гадать, почему
// камера молчит.
func (r *EventRepo) VisitorByCamera(ctx context.Context, allowed []uuid.UUID,
	since, until time.Time, objectClass string) ([]domain.VisitorCameraStat, error) {
	rows, err := r.db.Query(ctx, `
		SELECT c.id,
		       c.name,
		       COALESCE(c.status, ''),
		       c.enabled,
		       -- Линия считается настроенной, только если тип «line» включён и
		       -- в конфигурации ровно две точки: иначе детектор её не рисует, и
		       -- ноль пересечений — не поломка, а отсутствие настройки.
		       COALESCE('line' = ANY(dc.detect_types), false)
		           AND COALESCE(jsonb_array_length(dc.line), 0) = 2 AS has_line,
		       COALESCE(dc.line_direction, 'both'),
		       COUNT(e.id) FILTER (WHERE e.metadata->>'crossing' = 'forward'),
		       COUNT(e.id) FILTER (WHERE e.metadata->>'crossing' = 'backward')
		FROM cameras c
		LEFT JOIN detection_settings dc ON dc.camera_id = c.id
		LEFT JOIN detection_events e
		       ON e.camera_id = c.id
		      AND e.timestamp >= $1 AND e.timestamp < $4
		      AND e.metadata ? 'crossing'
		      AND ($3 = '' OR e.object_class = $3)
		WHERE ($2::uuid[] IS NULL OR c.id = ANY($2))
		GROUP BY c.id, c.name, c.status, c.enabled, dc.detect_types, dc.line,
		         dc.line_direction
		ORDER BY c.name
	`, since, allowed, objectClass, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.VisitorCameraStat, 0, 8)
	for rows.Next() {
		var s domain.VisitorCameraStat
		if err := rows.Scan(&s.CameraID, &s.CameraName, &s.Status, &s.Enabled,
			&s.EnabledLine, &s.LineDirection, &s.Entered, &s.Exited); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
