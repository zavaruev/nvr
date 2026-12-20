package postgres

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/textsearch"
	"github.com/rs/zerolog/log"
)

type EventRepo struct {
	db *pgxpool.Pool
}

func NewEventRepo(db *pgxpool.Pool) *EventRepo {
	return &EventRepo{db: db}
}

// List возвращает события с пагинацией. cameraID и objectClass —
// необязательные фильтры; пустые значения означают «без фильтра».
//
// from/to ограничивают период. Нужны архиву: чтобы показать детекции
// поверх записи, интерфейс запрашивает события только за её время, а не
// всю историю камеры.
func (r *EventRepo) List(ctx context.Context, cameraID *uuid.UUID, cameraIDs []uuid.UUID, objectClass string,
	from, to *time.Time, search, kind string, page, pageSize int) ([]domain.DetectionEvent, int64, error) {
	where := "WHERE 1=1"
	args := []interface{}{}
	argIdx := 1

	if cameraID != nil {
		where += " AND camera_id = $" + itoa(argIdx)
		args = append(args, cameraID.String())
		argIdx++
	}

	// cameraIDs — камеры, разрешённые тому, кто пришёл.
	//
	// nil означает «без ограничений» и ставится только когда доступ выдан ко
	// всему парку. Пустой непустой срез означает «не видно ни одной»: условие
	// ANY по пустому массиву не пропустит ничего — фильтровать список после
	// чтения нельзя, иначе в странице окажется меньше строк, чем просили,
	// а total покажет чужие события.
	if cameraIDs != nil {
		where += " AND camera_id = ANY($" + itoa(argIdx) + "::uuid[])"
		args = append(args, cameraIDs)
		argIdx++
	}

	// Фильтр по типу события: object, line, face, plate. Отдельно от класса
	// объекта: «только пересечения линии» и «только люди» — разные вопросы, и
	// одним фильтром по object_class их не задать.
	if kind != "" {
		where += " AND event_kind = $" + itoa(argIdx)
		args = append(args, kind)
		argIdx++
	}

	// Фильтр по классу объекта: нужен для просмотра «только номера» или
	// «только люди» — иначе нужный кадр теряется среди остальных.
	if objectClass != "" {
		where += " AND object_class = $" + itoa(argIdx)
		args = append(args, objectClass)
		argIdx++
	}

	if from != nil {
		where += " AND timestamp >= $" + itoa(argIdx)
		args = append(args, *from)
		argIdx++
	}
	if to != nil {
		where += " AND timestamp <= $" + itoa(argIdx)
		args = append(args, *to)
		argIdx++
	}

	// Поиск по распознанному номеру, по имени из справочника и по описанию
	// кадра. Номер хранится в метаданных события (ключ plate_text), имя —
	// в отдельной колонке, описание — в event_captions.
	//
	// Сравнение по шаблону «содержит»: оператор помнит фрагмент номера
	// («147», «АА47»), а не строку целиком. На десятках тысяч записей это
	// последовательный просмотр; при росте базы сюда нужен индекс pg_trgm.
	//
	// Класс объекта ищется тем же шаблоном: в архиве оператор пишет «машина»
	// или «person», и это должно находить события, даже если точный фильтр
	// по классу не задан.
	//
	// Описание кадра ищется полнотекстовым поиском (колонка ec.fts — это
	// to_tsvector('russian', text)). ILIKE здесь не годится: человек пишет
	// «красная машина», а в описании оно в другом падеже («Белый
	// автомобиль, дом с башней, забор, снег»), и точное вхождение фразы
	// не находило ничего. FTS приводит слова к основе и не зависит от падежа.
	if search != "" {
		pattern := "%" + search + "%"
		args = append(args, pattern)
		ph := itoa(argIdx)
		argIdx++
		cond := " AND (object_class ILIKE $" + ph +
			" OR metadata->>'plate_text' ILIKE $" + ph +
			" OR COALESCE(matched_name, '') ILIKE $" + ph
		// Запрос с цифрой — номер: к нему два особых правила.
		//
		// 1) Номер, набранный кириллицей («к136тк147»), в данных лежит
		//    латиницей (K136TK147) — без второго варианта поиск не находил
		//    ничего.
		// 2) Описание кадра (FTS) для номера не ищем: цифры в подписи дали бы
		//    случайные кадры («дом 136» и т. п.).
		if strings.ContainsAny(search, "0123456789") {
			if latin := textsearch.PlateLatin(search); latin != "" {
				cond += " OR metadata->>'plate_text' ILIKE $" + itoa(argIdx)
				args = append(args, "%"+latin+"%")
				argIdx++
			}
		} else {
			cond += " OR ec.fts @@ plainto_tsquery('russian', $" + ph + ")"
		}
		cond += ")"
		where += cond
	}

	// Total count
	//
	// Соединение с event_captions нужно и здесь: условие поиска ссылается
	// на ec.fts, а без JOIN подсчёт падал бы с «missing FROM-clause entry».
	var total int64
	countQuery := "SELECT COUNT(*) FROM detection_events e " +
		"LEFT JOIN event_captions ec ON ec.event_id = e.id " + where
	if err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	// snapshot_path и thumbnail_path могут быть NULL, а в domain это string:
	// без COALESCE rows.Scan падает, и запись молча теряется (было видно
	// «total есть, а список пуст»).
	query := `SELECT e.id, e.camera_id, e.timestamp, e.object_class, COALESCE(e.event_kind,'object'), e.confidence,
		e.bbox, e.track_id, COALESCE(e.snapshot_path,''), COALESCE(e.thumbnail_path,''),
		COALESCE(e.metadata,'{}'),
		COALESCE(c.name, '') as camera_name,
		COALESCE(e.match_type,'unknown'), e.matched_id, COALESCE(e.matched_name,''),
		COALESCE(ec.text, ''), COALESCE(e.triggers, '[]'), e.protected
		FROM detection_events e
		LEFT JOIN cameras c ON c.id = e.camera_id
		LEFT JOIN event_captions ec ON ec.event_id = e.id ` + where +
		` ORDER BY e.timestamp DESC LIMIT $` + itoa(argIdx) + ` OFFSET $` + itoa(argIdx+1)
	args = append(args, pageSize, offset)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	events := make([]domain.DetectionEvent, 0)
	for rows.Next() {
		var ev domain.DetectionEvent
		var bbox, metadata, triggers []byte
		if err := rows.Scan(&ev.ID, &ev.CameraID, &ev.Timestamp, &ev.ObjectClass,
			&ev.EventKind, &ev.Confidence, &bbox, &ev.TrackID, &ev.SnapshotPath, &ev.ThumbnailPath,
			&metadata, &ev.CameraName, &ev.MatchType, &ev.MatchedID, &ev.MatchedName,
			&ev.Caption, &triggers, &ev.Protected); err != nil {
			// Ошибку не глотаем молча: без лога причина «пустого списка»
			// при ненулевом total неочевидна.
			log.Warn().Err(err).Msg("не удалось прочитать событие детекции")
			continue
		}
		if bbox != nil {
			json.Unmarshal(bbox, &ev.BBox)
		}
		if metadata != nil {
			json.Unmarshal(metadata, &ev.Metadata)
		}
		if len(triggers) > 0 {
			json.Unmarshal(triggers, &ev.Triggers)
		}
		events = append(events, ev)
	}
	return events, total, nil
}

// CrossingStats возвращает число пересечений линии за период, отдельно по
// направлениям.
//
// Считается в базе, а не в интерфейсе: за сутки по одной камере событий
// бывают тысячи, и выгружать их целиком ради двух чисел нельзя.
// Признак направления лежит в metadata (ключ crossing), его ставит детектор
// в момент пересечения.
func (r *EventRepo) CrossingStats(ctx context.Context, cameraID uuid.UUID,
	since time.Time) (forward, backward int, err error) {
	err = r.db.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE metadata->>'crossing' = 'forward'),
			COUNT(*) FILTER (WHERE metadata->>'crossing' = 'backward')
		FROM detection_events
		WHERE camera_id = $1 AND timestamp >= $2 AND metadata ? 'crossing'
	`, cameraID, since).Scan(&forward, &backward)
	return forward, backward, err
}

func (r *EventRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.DetectionEvent, error) {
	var ev domain.DetectionEvent
	var bbox, metadata, triggers []byte
	err := r.db.QueryRow(ctx, `
		SELECT e.id, e.camera_id, e.timestamp, e.object_class, COALESCE(e.event_kind,'object'), e.confidence,
		e.bbox, e.track_id, COALESCE(e.snapshot_path,''), COALESCE(e.thumbnail_path,''),
		COALESCE(e.metadata,'{}'),
		COALESCE(c.name, '') as camera_name,
		COALESCE(e.match_type,'unknown'), e.matched_id, COALESCE(e.matched_name,''),
		COALESCE(ec.text, ''), COALESCE(e.triggers, '[]'), e.protected
		FROM detection_events e
		LEFT JOIN cameras c ON c.id = e.camera_id
		LEFT JOIN event_captions ec ON ec.event_id = e.id
		WHERE e.id = $1
	`, id).Scan(&ev.ID, &ev.CameraID, &ev.Timestamp, &ev.ObjectClass,
		&ev.EventKind, &ev.Confidence, &bbox, &ev.TrackID, &ev.SnapshotPath, &ev.ThumbnailPath,
		&metadata, &ev.CameraName, &ev.MatchType, &ev.MatchedID, &ev.MatchedName,
		&ev.Caption, &triggers, &ev.Protected)
	if err != nil {
		return nil, err
	}
	if bbox != nil {
		json.Unmarshal(bbox, &ev.BBox)
	}
	if metadata != nil {
		json.Unmarshal(metadata, &ev.Metadata)
	}
	if len(triggers) > 0 {
		json.Unmarshal(triggers, &ev.Triggers)
	}
	return &ev, nil
}

func itoa(i int) string {
	return strconv.Itoa(i)
}

// SetProtected включает или снимает у события защиту от удаления.
//
// Отдельный метод, а не общий Update: у события меняется ровно один
// признак, и затирать им остальные поля (их пишет детектор) нельзя.
// false при ошибке «не найдено» нужен вызывающему, чтобы отличить
// несуществующее событие от сбоя базы.
func (r *EventRepo) SetProtected(ctx context.Context, id uuid.UUID, protected bool) (bool, error) {
	tag, err := r.db.Exec(ctx,
		`UPDATE detection_events SET protected = $2 WHERE id = $1`, id, protected)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// Delete удаляет событие. Подписи, лица, атрибуты и векторы уходят
// каскадом внешних ключей, поэтому отдельно их удалять не нужно.
// false — события не было (уже удалено кем-то другим).
func (r *EventRepo) Delete(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := r.db.Exec(ctx, `DELETE FROM detection_events WHERE id = $1`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
