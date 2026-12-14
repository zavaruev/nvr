package telegrambot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nvr/backend/internal/textsearch"

	"github.com/google/uuid"
)

// PGStore читает сведения для сводки из PostgreSQL.
//
// Запросы узкие и с ограничением по времени: бот отвечает человеку, который
// ждёт ответа в чате, и тяжёлая аналитика здесь неуместна. Подробную
// статистику показывает страница «Статистика» — там свои запросы.
type PGStore struct {
	db *pgxpool.Pool
}

// NewPGStore собирает хранилище.
func NewPGStore(db *pgxpool.Pool) *PGStore {
	return &PGStore{db: db}
}

// KnownFaces возвращает справочник лиц для разрешения имён в задачах.
//
// Берём только включённые записи: выключенное лицо в распознавании не
// участвует, и подписка на него никогда бы не сработала.
func (s *PGStore) KnownFaces(ctx context.Context) ([]FaceRef, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("база недоступна")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	rows, err := s.db.Query(ctx,
		`SELECT id, name FROM known_faces WHERE enabled ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FaceRef
	for rows.Next() {
		var f FaceRef
		if err := rows.Scan(&f.ID, &f.Name); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Cameras возвращает камеры в порядке имени.
func (s *PGStore) Cameras(ctx context.Context) ([]Camera, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("база недоступна")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	rows, err := s.db.Query(ctx,
		`SELECT id, name, COALESCE(status, ''), enabled, COALESCE(ip, '')
		   FROM cameras ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cameras []Camera
	for rows.Next() {
		var c Camera
		if err := rows.Scan(&c.ID, &c.Name, &c.Status, &c.Enabled, &c.IP); err != nil {
			return nil, err
		}
		cameras = append(cameras, c)
	}
	return cameras, rows.Err()
}

// Summary считает события за период и запоминает последнее по каждой камере.
func (s *PGStore) Summary(ctx context.Context, since time.Time) (Summary, error) {
	out := Summary{Since: since, LastSeen: map[string]time.Time{}}
	if s == nil || s.db == nil {
		return out, fmt.Errorf("база недоступна")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	rows, err := s.db.Query(ctx,
		`SELECT object_class, COUNT(*)
		   FROM detection_events
		  WHERE timestamp >= $1
		  GROUP BY object_class
		  ORDER BY COUNT(*) DESC`, since)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	for rows.Next() {
		var c ClassCount
		if err := rows.Scan(&c.Class, &c.Count); err != nil {
			return out, err
		}
		out.Total += c.Count
		out.ByClass = append(out.ByClass, c)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// Последнее событие по камере: по нему видно, какие камеры «молчат»,
	// хотя формально на связи.
	lastRows, err := s.db.Query(ctx,
		`SELECT COALESCE(c.name, 'камера без имени'), MAX(e.timestamp)
		   FROM detection_events e
		   LEFT JOIN cameras c ON c.id = e.camera_id
		  WHERE e.timestamp >= $1
		  GROUP BY c.name`, since)
	if err != nil {
		return out, err
	}
	defer lastRows.Close()

	for lastRows.Next() {
		var name string
		var when time.Time
		if err := lastRows.Scan(&name, &when); err != nil {
			return out, err
		}
		out.LastSeen[name] = when
	}
	return out, lastRows.Err()
}

// RecentEvents отдаёт последние события с подписями и триггерами.
func (s *PGStore) RecentEvents(ctx context.Context, since time.Time, limit int) ([]Event, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("база недоступна")
	}
	if limit <= 0 {
		limit = 10
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	rows, err := s.db.Query(ctx,
		`SELECT e.timestamp,
		        COALESCE(c.name, 'камера без имени'),
		        e.object_class,
		        e.confidence,
		        COALESCE(e.caption, ''),
		        COALESCE(e.matched_name, ''),
		        COALESCE(e.triggers, '[]'::jsonb)
		   FROM detection_events e
		   LEFT JOIN cameras c ON c.id = e.camera_id
		  WHERE e.timestamp >= $1
		  ORDER BY e.timestamp DESC
		  LIMIT $2`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var e Event
		var triggers []struct {
			Type   string `json:"type"`
			Detail string `json:"detail"`
		}
		if err := rows.Scan(&e.Time, &e.Camera, &e.Class, &e.Conf, &e.Caption, &e.Matched, &triggers); err != nil {
			return nil, err
		}
		for _, t := range triggers {
			switch {
			case t.Type != "" && t.Detail != "":
				e.Triggers = append(e.Triggers, t.Type+": "+t.Detail)
			case t.Type != "":
				e.Triggers = append(e.Triggers, t.Type)
			case t.Detail != "":
				e.Triggers = append(e.Triggers, t.Detail)
			}
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// cameraArg превращает «нет области» в SQL NULL.
//
// uuid.Nil — это не «камера с нулевым идентификатором», а «без ограничения»:
// в условии `($N::uuid IS NULL OR …)` он и должен приходить как NULL.
func cameraArg(cameraID uuid.UUID) any {
	if cameraID == uuid.Nil {
		return nil
	}
	return cameraID
}

// SearchEvents ищет события по словам запроса за период.
//
// Зачем не сводка. Сводка отвечает на «что сейчас», а вопрос «найди шкода
// октавия» — про прошлое: машина была вчера, и в сегодняшних счётчиках её
// нет. Раньше помощник отвечал на такие вопросы словами «в сводке таких
// данных нет», и это было правдой про сводку и неправдой про архив.
//
// Ищем в два прохода. Сначала SQL по точному вхождению: подпись кадра,
// номер, имя из справочника, марка и модель. Затем, если ничего не нашли,
// проход по окну событий с той же «скелетной» сверкой слов, что и в поиске
// по архиву (internal/textsearch): «шкода» должно совпасть с «Skoda».
func (s *PGStore) SearchEvents(ctx context.Context, query string, since time.Time, limit int) ([]Event, error) {
	return s.SearchEventsIn(ctx, query, since, limit, uuid.Nil)
}

// SearchEventsIn — поиск в пределах камеры (cameraID == uuid.Nil — везде).
func (s *PGStore) SearchEventsIn(ctx context.Context, query string, since time.Time, limit int, cameraID uuid.UUID) ([]Event, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("база недоступна")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	// Первый проход: точное вхождение. Быстрый и предсказуемый.
	rows, err := s.db.Query(ctx,
		`SELECT e.id, e.camera_id, e.timestamp, COALESCE(c.name, 'камера без имени'),
		        e.object_class, e.confidence, COALESCE(ec.text, ''),
		        COALESCE(e.matched_name, ''),
		        COALESCE(e.metadata->>'plate_text', ''),
		        COALESCE(e.snapshot_path, '')
		   FROM detection_events e
		   LEFT JOIN cameras c ON c.id = e.camera_id
		   LEFT JOIN event_captions ec ON ec.event_id = e.id
		  WHERE e.timestamp >= $1
		    AND ($4::uuid IS NULL OR e.camera_id = $4)
		    AND (COALESCE(ec.text, '') ILIKE $2
		         OR COALESCE(e.matched_name, '') ILIKE $2
		         OR COALESCE(e.metadata->>'plate_text', '') ILIKE $2
		         OR COALESCE(e.metadata->>'vehicle_make', '') ILIKE $2
		         OR COALESCE(e.metadata->>'vehicle_model', '') ILIKE $2)
		  ORDER BY e.timestamp DESC
		  LIMIT $3`, since, "%"+query+"%", limit, cameraArg(cameraID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Event, 0, limit)
	for rows.Next() {
		var (
			e     Event
			plate string
		)
		if err := rows.Scan(&e.ID, &e.CameraID, &e.Time, &e.Camera, &e.Class, &e.Conf,
			&e.Caption, &e.Matched, &plate, &e.Snapshot); err != nil {
			return nil, err
		}
		if plate != "" && e.Matched == "" {
			e.Matched = plate
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		return out, nil
	}

	// Второй проход: сверка слов. Нужна, когда человек пишет марку
	// по-русски, а в данных она латиницей.
	skeletonRows, err := s.db.Query(ctx,
		`SELECT e.id, e.camera_id, e.timestamp, COALESCE(c.name, 'камера без имени'),
		        e.object_class, e.confidence, COALESCE(ec.text, ''),
		        COALESCE(e.matched_name, ''),
		        COALESCE(e.metadata->>'plate_text', ''),
		        COALESCE(e.metadata->>'vehicle_make', ''),
		        COALESCE(e.metadata->>'vehicle_model', ''),
		        COALESCE(e.snapshot_path, '')
		   FROM detection_events e
		   LEFT JOIN cameras c ON c.id = e.camera_id
		   LEFT JOIN event_captions ec ON ec.event_id = e.id
		  WHERE e.timestamp >= $1
		    AND ($2::uuid IS NULL OR e.camera_id = $2)
		  ORDER BY e.timestamp DESC
		  LIMIT 1500`, since, cameraArg(cameraID))
	if err != nil {
		return nil, err
	}
	defer skeletonRows.Close()

	words := strings.Fields(query)
	for skeletonRows.Next() && len(out) < limit {
		var (
			e                      Event
			plate, makeName, model string
		)
		if err := skeletonRows.Scan(&e.ID, &e.CameraID, &e.Time, &e.Camera, &e.Class,
			&e.Conf, &e.Caption, &e.Matched, &plate, &makeName, &model, &e.Snapshot); err != nil {
			return nil, err
		}
		ok := true
		for _, word := range words {
			if len([]rune(word)) < 4 {
				continue
			}
			if textsearch.VehicleWordsMatch(word, makeName) ||
				textsearch.VehicleWordsMatch(word, model) ||
				textsearch.VehicleTextMatches(word, e.Caption) ||
				textsearch.VehicleTextMatches(word, e.Matched) ||
				textsearch.VehicleTextMatches(word, plate) {
				continue
			}
			ok = false
			break
		}
		if !ok {
			continue
		}
		if plate != "" && e.Matched == "" {
			e.Matched = plate
		}
		out = append(out, e)
	}
	return out, skeletonRows.Err()
}
