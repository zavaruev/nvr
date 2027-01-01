package telegrambot

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nvr/backend/internal/textsearch"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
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

// speechEvents ищет фразы, в которых прозвучали слова запроса.
//
// Возвращает события речи в том же виде, что и события детекции: в Caption
// лежит сказанная фраза, в Matched — узнанный голос. Снимка у речи нет —
// поиск покажет запись вокруг этого момента (см. ClipAt).
func (s *PGStore) speechEvents(
	ctx context.Context, query string, since, until time.Time, limit int, cameraID uuid.UUID,
) ([]Event, error) {
	phrase := speechQueryWords(query)
	if phrase == "" {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	var untilArg any
	if !until.IsZero() {
		untilArg = until
	}

	rows, err := s.db.Query(ctx, `
		SELECT a.id, a.camera_id, a.timestamp, COALESCE(c.name, 'камера без имени'),
		       COALESCE(a.transcript, ''),
		       COALESCE(a.metadata->'speaker'->>'name', '')
		  FROM audio_events a
		  LEFT JOIN cameras c ON c.id = a.camera_id
		 WHERE a.timestamp >= $1
		   AND ($4::timestamptz IS NULL OR a.timestamp <= $4::timestamptz)
		   AND ($2::uuid IS NULL OR a.camera_id = $2)
		   AND a.event_class = 'speech'
		   AND COALESCE(a.transcript, '') <> ''
		   AND to_tsvector('russian', a.transcript) @@ websearch_to_tsquery('russian', $3)
		 ORDER BY a.timestamp DESC
		 LIMIT $5`, since, cameraArg(cameraID), phrase, untilArg, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Event, 0, limit)
	for rows.Next() {
		var e Event
		if scanErr := rows.Scan(&e.ID, &e.CameraID, &e.Time, &e.Camera,
			&e.Caption, &e.Matched); scanErr != nil {
			return nil, scanErr
		}
		e.Class = "speech"
		out = append(out, e)
	}
	return out, rows.Err()
}

// speechQueryWords — слова запроса, которые могут прозвучать в речи.
//
// Служебные слова вопроса («кто», «говорил», «про») выброшены: в сказанной
// фразе их нет, а требование их совпадения не нашло бы ничего. Короткие
// слова тоже мимо — «в», «на», «и» встречаются где угодно.
func speechQueryWords(query string) string {
	words := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for _, raw := range strings.Fields(strings.ToLower(query)) {
		word := strings.TrimFunc(raw, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if len([]rune(word)) < 3 || seen[word] {
			continue
		}
		if searchStopWords[word] || searchQuestionWords[word] || searchSystemWords[word] {
			continue
		}
		seen[word] = true
		words = append(words, word)
	}
	return strings.Join(words, " ")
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
func (s *PGStore) SearchEvents(ctx context.Context, query string, since, until time.Time, limit int) ([]Event, error) {
	return s.SearchEventsIn(ctx, query, since, until, limit, uuid.Nil)
}

// SearchEventsIn — поиск в пределах камеры (cameraID == uuid.Nil — везде).
//
// until — верхняя граница окна; нулевое время означает «до сейчас».
// Пустой query допустим: тогда возвращаются все события окна (нужен вопросам
// без предмета — «что было вчера ночью»).
func (s *PGStore) SearchEventsIn(ctx context.Context, query string, since, until time.Time, limit int, cameraID uuid.UUID) ([]Event, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("база недоступна")
	}
	query = strings.TrimSpace(query)
	if limit <= 0 {
		limit = 5
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	// Верхняя граница окна: nil в параметре с кастом ::timestamptz — это NULL,
	// и условие просто не действует. Так запрос остаётся одним текстом
	// для обоих случаев.
	var untilArg any
	if !until.IsZero() {
		untilArg = until
	}

	// Предмета вопроса нет, а окно задано — например «что было вчера
	// ночью». Ищем просто события окна: без условия по словам.
	if query == "" {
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
			    AND ($3::timestamptz IS NULL OR e.timestamp <= $3::timestamptz)
			    AND ($2::uuid IS NULL OR e.camera_id = $2)
			  ORDER BY e.timestamp DESC
			  LIMIT $4`, since, cameraArg(cameraID), untilArg, limit)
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
		return out, rows.Err()
	}

	// Первый проход: описание кадра и точное вхождение.
	//
	// Описание ищется полнотекстовым поиском (ec.fts — to_tsvector('russian',
	// text)): человек говорит «красную машину», а в описании оно в именительном
	// падеже или вообще другим словом («Белый автомобиль…»). Простое вхождение
	// фразы находило только точную копию и почти всегда мимо; FTS приводит
	// слова к основе и порядок слов ему не важен.
	//
	// Остальные поля — по-прежнему «содержит»: номер, марка и имя в справочнике
	// — короткие строки, и по ним достаточно подстроки.
	// Номер — это цифры и латиница без пробелов: «136», «K136TK147». По
	// описанию кадра такой запрос не ищем: в подписях цифры попадаются
	// редко, зато случайное совпадение («дом 136») давало кадр, к номеру
	// не относящийся. Отсекаем FTS, когда в запросе есть цифра.
	captionCond := "FALSE"
	if !strings.ContainsAny(query, "0123456789") {
		captionCond = "ec.fts @@ plainto_tsquery('russian', $5)"
	}
	// Номер, набранный кириллицей («к136тк147»), в данных лежит латиницей
	// (K136TK147). Второй вариант ищется тем же ILIKE.
	latinCond := ""
	plateLatin := "%" + query + "%"
	if strings.ContainsAny(query, "0123456789") {
		if latin := textsearch.PlateLatin(query); latin != "" {
			latinCond = " OR COALESCE(e.metadata->>'plate_text', '') ILIKE $8"
			plateLatin = "%" + latin + "%"
		}
	}
	// Сортировка: точное совпадение номера и номер, начинающийся с запроса,
	// — выше. «136» иначе выдавал все номера, где оно есть (K136TK147,
	// W136TK77, K136TA0197…), вперемешку по времени; оператору же нужен
	// тот номер, который он набрал целиком.
	// Аргументы — по числу плейсхолдеров: $8 есть в тексте запроса только
	// тогда, когда найден второй (латинский) вариант номера. Лишний
	// аргумент pgx не принимает («expected 7 arguments, got 8»), и поиск
	// по номеру падал целиком.
	queryArgs := []any{since, "%" + query + "%", limit, cameraArg(cameraID), query, query + "%", untilArg}
	if latinCond != "" {
		queryArgs = append(queryArgs, plateLatin)
	}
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
		    AND ($7::timestamptz IS NULL OR e.timestamp <= $7::timestamptz)
		    AND ($4::uuid IS NULL OR e.camera_id = $4)
		    AND (`+captionCond+latinCond+`
		         OR COALESCE(e.matched_name, '') ILIKE $2
		         OR COALESCE(e.metadata->>'plate_text', '') ILIKE $2
		         OR COALESCE(e.metadata->>'vehicle_make', '') ILIKE $2
		         OR COALESCE(e.metadata->>'vehicle_model', '') ILIKE $2)
		  ORDER BY (upper(COALESCE(e.metadata->>'plate_text', '')) = upper($5)) DESC,
		           (upper(COALESCE(e.metadata->>'plate_text', '')) LIKE upper($6)) DESC,
		           e.timestamp DESC
		  LIMIT $3`, queryArgs...)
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

	// Речь: фразы, в которых прозвучали слова запроса.
	//
	// Распознанная речь лежит в другой таблице (audio_events), и раньше
	// помощник о ней не знал вовсе: на вопрос «найди, где говорили про
	// кролика» он отвечал «ничего не нашёл», хотя фразы в журнале есть.
	// Совпадение слов — полнотекстовое с русской морфологией: человек
	// пишет «кролик», а Whisper записал «кролика».
	speech, speechErr := s.speechEvents(ctx, query, since, until, limit, cameraID)
	if speechErr != nil {
		log.Warn().Err(speechErr).Str("query", query).Msg("помощник: поиск по речи не удался")
	} else if len(speech) > 0 {
		out = append(out, speech...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}

	if len(out) > 0 {
		return out, nil
	}

	// Запрос с цифрой — это номер, а не марка. Скелетный проход для него не
	// только не нужен, но и вреден: слова короче четырёх букв в нём
	// пропускаются (см. цикл ниже), а с номером «136» именно оно и есть
	// главное — оставалось одно слово «заборе», и поиск находил любое
	// событие с «забор» в подписи. Отсюда «куча событий не в тему».
	if strings.ContainsAny(query, "0123456789") {
		return out, nil
	}

	// Второй проход: сверка слов. Нужна, когда человек пишет марку
	// по-русски, а в данных она латиницей («шкода» против «Skoda»):
	// полнотекстовый поиск по русскому словарю латиницу так не сведёт.
	//
	// Лимит — 20000 событий: раньше стояло 1500, и поиск не видел больше
	// половины недельного архива (за неделю событий бывает 7–8 тысяч):
	// «найди красную машину» ничего не находил, хотя событие было вчера.
	// Сортировка сначала по времени, лимит — защита от разбора всего архива
	// целиком, а не обычный случай.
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
		    AND ($3::timestamptz IS NULL OR e.timestamp <= $3::timestamptz)
		    AND ($2::uuid IS NULL OR e.camera_id = $2)
		  ORDER BY e.timestamp DESC
		  LIMIT 20000`, since, cameraArg(cameraID), untilArg)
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
