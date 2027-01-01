package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/llm"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/nvr/backend/internal/textsearch"
	"github.com/nvr/backend/internal/vector"
	"github.com/rs/zerolog/log"
)

// TextEmbedder превращает текстовый запрос в вектор.
//
// Интерфейс, а не конкретный клиент: обработчик не должен зависеть от
// способа доставки запроса в модель (сейчас это NATS до контейнера
// детектора), а тесты обходятся заглушкой.
type TextEmbedder interface {
	// EmbedText возвращает вектор запроса, имя модели и её параметры
	// калибровки (масштаб и сдвиг логита). Без них косинус нельзя перевести
	// в вероятность: у SigLIP шкала косинуса на порядок меньше, чем у CLIP.
	EmbedText(ctx context.Context, text string) ([]float32, string, float64, float64, error)
}

// ArchiveSearchHandler ищет записи по описанию: «красная машина», «человек
// с собакой», «фургон у калитки».
//
// Работает поверх векторов событий: детектор считает CLIP-вектор кадра,
// бэкенд считает вектор запроса той же моделью и сравнивает их косинусом.
// Сравнение идёт в памяти по событиям выбранного окна — для нашего объёма
// (сотни событий в сутки) это быстрее и проще, чем векторный индекс в базе.
type ArchiveSearchHandler struct {
	db       *pgxpool.Pool
	embedder TextEmbedder
	// guard — что видно тому, кто пришёл: поиск по архиву фильтруется по
	// доступу к камере так же, как список камер и шкала дня.
	guard *AccessGuard

	// vecOnce/vecOK — есть ли в базе pgvector. Проверяем лениво и один раз:
	// на установке без расширения поиск должен работать старым путём,
	// а не падать на каждом запросе.
	vecOnce sync.Once
	vecOK   bool

	// trgmOnce/trgmOK — есть ли pg_trgm: без него нельзя спросить у базы
	// похожесть номеров, и поиск остаётся точным.
	trgmOnce sync.Once
	trgmOK   bool

	// llm — разбор запроса языковой моделью. nil допустим: тогда работает
	// словарь, и поиск ничем не отличается от прежнего.
	llm *llm.Client

	// Кэш разобранных запросов. Модель на процессоре отвечает секунды,
	// а один и тот же запрос оператор повторяет часто (правит цвет, меняет
	// период). Кэш экономит и время ответа, и нагрузку на модель.
	parseMu    sync.Mutex
	parseCache map[string]cachedParse

	// Предохранитель модели. Когда она не ответила за таймаут (например,
	// видеопамять занята детектором, и текстовая модель уехала на процессор),
	// каждый следующий поиск ждал бы те же 25 секунд впустую. После отказа
	// разбор фразы на время уходит на словарь, а модель пробуется снова
	// через llmRetryAfter.
	llmMu        sync.Mutex
	llmDownUntil time.Time
	llmLastError string
	// llmFailures — сколько раз подряд модель не ответила. Пауза растёт:
	// одна неудача ещё может быть случайной, три подряд означают, что
	// модель надолго уехала на процессор, и ждать её на каждом поиске
	// бессмысленно.
	llmFailures int
}

// cachedParse — результат разбора запроса, сохранённый в кэше.
type cachedParse struct {
	search archiveSearch
	source string
}

// WithLLM подключает разбор запросов моделью.
func (h *ArchiveSearchHandler) WithLLM(client *llm.Client) *ArchiveSearchHandler {
	h.llm = client
	return h
}

// NewArchiveSearchHandler создаёт обработчик поиска по смыслу.
func NewArchiveSearchHandler(db *pgxpool.Pool, embedder TextEmbedder) *ArchiveSearchHandler {
	return &ArchiveSearchHandler{db: db, embedder: embedder}
}

// WithGuard подключает проверку доступа к камерам.
func (h *ArchiveSearchHandler) WithGuard(guard *AccessGuard) *ArchiveSearchHandler {
	h.guard = guard
	return h
}

// SemanticResult — одно найденное событие.
type SemanticResult struct {
	EventID    string `json:"event_id"`
	CameraID   string `json:"camera_id"`
	CameraName string `json:"camera_name"`
	// RecordingID — запись, в которой лежит это событие. Пусто, если клипа
	// за событие нет: детекция была, а запись не велась.
	RecordingID string `json:"recording_id,omitempty"`
	Timestamp   string `json:"timestamp"`
	ObjectClass string `json:"object_class"`
	// Color — цвет объекта из признаков, посчитанных детектором.
	Color string `json:"color,omitempty"`
	// Score — косинусное сходство с запросом. Ноль означает, что событие
	// нашлось по словам (класс, номер, цвет), а не по картинке.
	Score float32 `json:"score"`
	// Lexical — событие совпало по точным признакам.
	Lexical bool `json:"lexical,omitempty"`
	// ByCaption — событие нашлось по тексту подписи, а не по классу, номеру
	// или имени. Подпись считает маленькая зрячая модель, и она может
	// ошибиться в цвете или предмете. Оператор должен видеть, что кадр
	// нашёлся по описанию, а не по факту — поверить подписи легче, чем
	// кадру за ней.
	ByCaption bool `json:"by_caption,omitempty"`
	// PlateMatch — насколько точно совпал номер: plateMatchExact — номер
	// целиком, plateMatchCore — без кода региона (его OCR путает чаще
	// всего), plateMatchFuzzy — похожий номер с ошибкой чтения. Пусто, если
	// совпадение не по номеру: оператор видит, чему верить, а чему нет.
	PlateMatch   string `json:"plate_match,omitempty"`
	SnapshotPath string `json:"snapshot_path,omitempty"`
	// Caption — описание кадра, посчитанное зрячей моделью. Есть, только
	// когда подписи включены и модель успела обработать событие.
	Caption string `json:"caption,omitempty"`
	// MatchedName — имя из справочника: человек или владелец номера.
	// По нему оператор и ищет «когда видели Катю».
	MatchedName string `json:"matched_name,omitempty"`
	// Vehicle — описание машины из события о номере: то, что насчитала
	// модель атрибутов (марка, модель, кузов, цвет, ракурс, год).
	//
	// Нужно результатам поиска: запрос «белая камри» находит кадры по этим
	// признакам, и оператор должен видеть, по чему именно совпало. Пусто,
	// если событие не о номере или атрибуты на камере выключены.
	Vehicle *VehicleDescription `json:"vehicle,omitempty"`
	// PlateText — номер, прочитанный детектором или самой камерой.
	//
	// В выдаче поиска он нужен рядом с описанием машины: по номеру
	// оператор и понимает, тот ли это кадр, что он искал.
	PlateText string `json:"plate_text,omitempty"`
}

// VehicleDescription — атрибуты машины из метаданных события.
//
// Поля отдельные, а не готовая строка: интерфейс собирает из них подпись
// сам, как и в журнале событий, а API не должен диктовать оформление.
type VehicleDescription struct {
	Make        string `json:"make,omitempty"`
	Model       string `json:"model,omitempty"`
	Body        string `json:"body,omitempty"`
	Color       string `json:"color,omitempty"`
	Orientation string `json:"orientation,omitempty"`
	// Kind — тип кузова по IR-детектору номеров (sedan, suv, van).
	// В отличие от остальных полей есть и без движка атрибутики.
	Kind string `json:"kind,omitempty"`
	// Год выпуска — диапазоном: оценка модели, а не точная дата.
	YearFrom int `json:"year_from,omitempty"`
	YearTo   int `json:"year_to,omitempty"`
}

// vehicleFromMetadata собирает описание машины из метаданных события.
//
// Возвращает nil, если ни одного атрибута нет: пустой объект в ответе
// выглядел бы как «модель посмотрела и ничего не сказала», хотя чаще всего
// атрибуты на этой камере просто не считаются.
func vehicleFromMetadata(raw []byte) *VehicleDescription {
	if len(raw) == 0 {
		return nil
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil
	}
	text := func(key string) string {
		if v, ok := meta[key].(string); ok {
			return v
		}
		return ""
	}
	number := func(key string) int {
		if v, ok := meta[key].(float64); ok {
			return int(v)
		}
		return 0
	}
	out := VehicleDescription{
		Make:        text("vehicle_make"),
		Model:       text("vehicle_model"),
		Body:        text("vehicle_body"),
		Color:       text("vehicle_color"),
		Orientation: text("vehicle_orientation"),
		Kind:        text("vehicle_kind"),
		YearFrom:    number("vehicle_year_from"),
		YearTo:      number("vehicle_year_to"),
	}
	if out == (VehicleDescription{}) {
		return nil
	}
	return &out
}

// plateFromMetadata достаёт текст номера из метаданных события.
func plateFromMetadata(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var meta struct {
		PlateText string `json:"plate_text"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.PlateText)
}

// attachVehicle дополняет результаты описанием машины.
//
// Один запрос на все результаты, а не по одному на событие: у поиска бывает
// сорок находок, и сорок обращений к базе ради подписи — лишняя работа на
// каждый запрос оператора.
func (h *ArchiveSearchHandler) attachVehicle(ctx context.Context, results []SemanticResult) {
	if len(results) == 0 {
		return
	}

	ids := make([]uuid.UUID, 0, len(results))
	for _, result := range results {
		if id, err := uuid.Parse(result.EventID); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT id, metadata FROM detection_events WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		// Описание машины — дополнение: без него результат поиска всё равно
		// полезен, кадр и время на месте.
		log.Warn().Err(err).Msg("не удалось прочитать атрибуты машины для результатов поиска")
		return
	}
	defer rows.Close()

	byID := make(map[string]*VehicleDescription, len(results))
	plateByID := make(map[string]string, len(results))
	for rows.Next() {
		var (
			id  uuid.UUID
			raw []byte
		)
		if scanErr := rows.Scan(&id, &raw); scanErr != nil {
			continue
		}
		if vehicle := vehicleFromMetadata(raw); vehicle != nil {
			byID[id.String()] = vehicle
		}
		if plate := plateFromMetadata(raw); plate != "" {
			plateByID[id.String()] = plate
		}
	}
	for i := range results {
		if vehicle, ok := byID[results[i].EventID]; ok {
			results[i].Vehicle = vehicle
		}
		if plate, ok := plateByID[results[i].EventID]; ok {
			results[i].PlateText = plate
		}
	}
}

// Search ищет события по текстовому описанию.
//
// Параметры:
//
//	q                — что искать («красная машина», «человек с сумкой»)
//	date             — день (YYYY-MM-DD), по умолчанию сегодняшний
//	from_time/to_time — окно внутри суток
//	camera_id/cameras — ограничение камерами
//	limit            — сколько результатов вернуть (по умолчанию 40)
func (h *ArchiveSearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	// similar_to — поиск «похожих» на уже найденное событие. Тогда текст
	// не нужен: вектором запроса служит вектор самого события.
	similarTo := strings.TrimSpace(r.URL.Query().Get("similar_to"))
	if query == "" && similarTo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q is required"})
		return
	}
	if h.embedder == nil && similarTo == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "semantic search is disabled",
		})
		return
	}

	// Окно поиска.
	//
	// date — один день, как было раньше. from_date/to_date задают период
	// включительно: вопрос «когда была чёрная машина» почти никогда не
	// укладывается в сутки, а раньше окно шире дня было невозможно.
	day := strings.TrimSpace(r.URL.Query().Get("date"))
	if day == "" {
		day = time.Now().In(localZone()).Format("2006-01-02")
	}
	parsedDay, err := time.ParseInLocation("2006-01-02", day, localZone())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid date"})
		return
	}

	windowStart := time.Date(parsedDay.Year(), parsedDay.Month(), parsedDay.Day(), 0, 0, 0, 0, localZone())
	windowEnd := windowStart.AddDate(0, 0, 1)

	fromDate := strings.TrimSpace(r.URL.Query().Get("from_date"))
	toDate := strings.TrimSpace(r.URL.Query().Get("to_date"))
	multiDay := fromDate != "" || toDate != ""
	if multiDay {
		if fromDate != "" {
			parsed, parseErr := time.ParseInLocation("2006-01-02", fromDate, localZone())
			if parseErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid from_date"})
				return
			}
			windowStart = time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, localZone())
		}
		if toDate != "" {
			parsed, parseErr := time.ParseInLocation("2006-01-02", toDate, localZone())
			if parseErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid to_date"})
				return
			}
			// Конец периода — начало следующего дня: оператор указывает
			// дату включительно, а не «до полуночи».
			windowEnd = time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, localZone()).AddDate(0, 0, 1)
		}
	} else {
		if raw := strings.TrimSpace(r.URL.Query().Get("from_time")); raw != "" {
			minutes, ok := parseClockParam(raw)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid from_time"})
				return
			}
			windowStart = windowStart.Add(time.Duration(minutes) * time.Minute)
		}
		if raw := strings.TrimSpace(r.URL.Query().Get("to_time")); raw != "" {
			minutes, ok := parseClockParam(raw)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid to_time"})
				return
			}
			if minutes < 24*60 {
				windowEnd = time.Date(parsedDay.Year(), parsedDay.Month(), parsedDay.Day(), 0, 0, 0, 0, localZone()).
					Add(time.Duration(minutes) * time.Minute)
			}
		}
	}
	if !windowEnd.After(windowStart) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty time range"})
		return
	}

	// Ограничение периода. Без него запрос «за всё время» прочитал бы весь
	// архив и держал бы его в памяти. Три месяца — компромисс: больше
	// оператор за один раз не просматривает, а индексы это выдерживают.
	const maxSpan = 92 * 24 * time.Hour
	if windowEnd.Sub(windowStart) > maxSpan {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "time range is too wide (max 92 days)"})
		return
	}

	limit := 40
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}
	// Смещение — для листания найденного: после объединения двух выдач
	// порядок устойчив, и страницы не «прыгают».
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed >= 0 && parsed <= 2000 {
			offset = parsed
		}
	}

	// Камеры: то, что просил оператор, пересечённое с тем, что ему можно.
	requested, camerasOK := parseCameraFilter(r)
	if !camerasOK {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid camera_id"})
		return
	}
	cameraFilter := intersectCameras(requested, allowedCameraFilter(r, h.guard))
	if cameraFilter != nil && len(cameraFilter) == 0 {
		// Доступ есть только к камерам, которых нет в запросе.
		writeJSON(w, http.StatusOK, map[string]any{
			"query": query, "results": []SemanticResult{}, "total": 0,
		})
		return
	}

	// Вектор запроса: либо модель считает его по тексту, либо берём уже
	// посчитанный вектор события-образца (поиск «похожих»).
	var (
		queryVector []float32
		model       string
		// Параметры калибровки: score = sigmoid(scale*cos + bias).
		// Нули означают «модель их не отдаёт» — тогда работаем с косинусом.
		modelScale float64
		modelBias  float64
	)
	if similarTo != "" {
		queryVector, model, err = h.vectorForEvent(r.Context(), similarTo, cameraFilter)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
			return
		}
	} else {
		vector, name, scale, bias, embedErr := h.embedder.EmbedText(r.Context(), query)
		err = embedErr
		if err != nil {
			log.Warn().Err(err).Str("query", query).Msg("модель поиска по смыслу недоступна")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "semantic model is not ready",
			})
			return
		}
		queryVector, model = vector, name
		modelScale, modelBias = scale, bias
	}

	// Разбор запроса нужен до сравнения векторов: если оператор назвал цвет,
	// векторные результаты другого цвета отбрасываются. CLIP на вопрос «какой
	// цвет» отвечает приблизительно, а metadata — точно.
	// Если настроена языковая модель, фразу разбирает она: словарь не знает
	// «клетчатой рубашки» и не отличает «женщину» от «человека».
	requestStarted := time.Now()
	search, parsedBy, parseErr, parseSpent := h.parseQueryDetailed(r.Context(), query)

	// Оператор может снять условие, которое сервер вывел из фразы:
	// «найдено person · red», а нужна любая красная одежда или любой
	// человек. Тогда интерфейс передаёт drop=colors или drop=classes —
	// так фильтр снимается без переписывания запроса.
	// Имя из справочника — точный критерий, а не «похожее». Оператор,
	// который спрашивает «когда система видела Катю», ждёт её кадры, а не
	// подборку похожих людей: векторную выдачу в этом случае не смешиваем.
	byName := h.queryIsReferenceName(r.Context(), query)

	for _, item := range strings.Split(r.URL.Query().Get("drop"), ",") {
		switch strings.TrimSpace(item) {
		case "colors":
			search.Colors = nil
		case "classes":
			search.Classes = nil
		case "vehicle":
			search.Vehicle = nil
		}
	}

	// Оценка сходства. Если модель отдала и масштаб, и сдвиг логита, считаем
	// вероятность: sigmoid(scale*cos + bias). Так обучен SigLIP, и только так
	// его маленькие косинусы (0.05 — уже уверенное совпадение) ложатся в
	// осмысленный порог. У CLIP сдвига нет: он обучался softmax-лоссом, и
	// sigmoid там давал бы единицу на любом кадре — поэтому признак
	// калибровки именно сдвиг, а не масштаб.
	calibrated := modelBias != 0
	minScore := defaultMinScore(model, calibrated)
	if raw := r.URL.Query().Get("min_score"); raw != "" {
		if parsed, parseErr := strconv.ParseFloat(raw, 32); parseErr == nil && parsed >= 0 && parsed <= 1 {
			minScore = float32(parsed)
		}
	}

	// Пороги, заданные на камеру. Косинус CLIP зависит от того, что
	// вообще попадает в кадр: в тёмном коридоре он ниже, и общий порог
	// отсекает там всё. Порог из запроса (min_score) сильнее настройки
	// камеры — оператор, двигающий ползунок, должен видеть эффект.
	cameraScores := h.cameraSearchThresholds(r.Context())

	// Сколько кандидатов просить у векторной выдачи: страница плюс смещение,
	// с запасом на отсев по порогу. Верхняя граница держит память и время
	// ответа, когда порог низкий и подходящих событий тысячи.
	want := offset + limit
	if want < 60 {
		want = 60
	}
	if want > 500 {
		want = 500
	}

	// collect собирает объединённую выдачу для одного варианта разбора
	// запроса. Вынесено в функцию, потому что при пустом результате строгого
	// цвета поиск повторяется без него.
	collect := func(parsed archiveSearch) ([]SemanticResult, error) {
		// Похожесть номеров спрашиваем у базы только если расширение есть:
		// без pg_trgm запрос с similarity() падает, а поиск по номеру и без
		// него работает — точно, как раньше.
		parsed.fuzzy = h.pgTrgmReady(r.Context())
		var vectorHits []SemanticResult
		if !byName {
			var vecErr error
			vectorHits, vecErr = h.vectorHits(r.Context(), windowStart, windowEnd, cameraFilter,
				model, queryVector, parsed, minScore, cameraScores, calibrated, modelScale, modelBias, want)
			if vecErr != nil {
				return nil, vecErr
			}
		}

		var lexicalHits []SemanticResult
		if parsed.Query != "" {
			hits, lexErr := h.lexicalCandidates(r.Context(), windowStart, windowEnd, cameraFilter, parsed, want)
			if lexErr != nil {
				// Ошибка точного поиска не должна убирать векторную выдачу.
				log.Warn().Err(lexErr).Msg("не удалось выполнить поиск по признакам")
			} else {
				lexicalHits = hits
			}
		}

		// Речь: моменты, когда слова запроса прозвучали. У речи нет кадра,
		// поэтому в векторную выдачу она не попадает вовсе — только сюда,
		// отдельным запросом по audio_events.
		var speechHits []SemanticResult
		if parsed.Query != "" {
			hits, speechErr := h.speechCandidates(r.Context(), windowStart, windowEnd, cameraFilter, parsed, want)
			if speechErr != nil {
				// Ошибка поиска по речи не должна убирать найденные кадры.
				log.Warn().Err(speechErr).Msg("не удалось выполнить поиск по речи")
			} else {
				speechHits = hits
			}
		}
		return exactFirst(fuseResults(fuseResults(vectorHits, lexicalHits, 0), speechHits, 0)), nil
	}

	// Статистика окна нужна только для объяснения пустой выдачи: сколько
	// событий за период, у скольких есть вектор и какое лучшее сходство.
	// Это один дешёвый запрос, зато оператор видит причину, а не пустой экран.
	stats := h.windowDiagnostics(r.Context(), windowStart, windowEnd, cameraFilter,
		model, queryVector, minScore)

	// Слияние без ограничения: total должен показывать, сколько всего
	// нашлось, а не сколько влезло в страницу. Раньше в total уходила
	// длина уже обрезанного списка, и интерфейс всегда показывал ≤ limit.
	all, err := collect(search)
	if err != nil {
		log.Error().Err(err).Msg("не удалось найти похожие события")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "query failed"})
		return
	}

	// Марка или модель названа, а совпадений нет: повторяем без неё, но
	// только когда остались другие признаки запроса. Причина в том, что
	// марка и модель пишутся только у событий, где их узнал движок mm2, и в
	// его таблице 1234 пары — ВАЗ-2110 там нет вовсе. Ослаблять условие для
	// запроса «ваз 2110» без остальных признаков нельзя: вернулись бы
	// полсотни случайных машин, то есть ровно тот шум, из-за которого поиск
	// перестают считать поиском.
	vehicleRelaxed := false
	relaxedSearch := search
	if len(all) == 0 && len(search.Vehicle) > 0 &&
		(len(search.Classes) > 0 || len(search.Colors) > 0 || len(search.Kinds) > 0) {
		relaxed := search
		relaxed.Vehicle = nil
		if relaxedAll, relaxedErr := collect(relaxed); relaxedErr == nil && len(relaxedAll) > 0 {
			all = relaxedAll
			vehicleRelaxed = true
			relaxedSearch = relaxed
		}
	}

	// Цвет назван, а совпадений нет: повторяем без него и сообщаем об этом.
	// Причина в том, что цвет считается по вырезу, а не по одежде, и на
	// ночных кадрах его нет вовсе. Молча вернуть пустоту здесь хуже, чем
	// показать похожие кадры с пометкой «цвет не совпал».
	colorRelaxed := false
	if len(all) == 0 && len(search.Colors) > 0 {
		relaxed := relaxedSearch
		relaxed.Colors = nil
		if relaxedAll, relaxedErr := collect(relaxed); relaxedErr == nil && len(relaxedAll) > 0 {
			all = relaxedAll
			colorRelaxed = true
		}
	}
	total := len(all)
	results := all
	if offset > 0 && offset < len(all) {
		results = all[offset:]
	} else if offset >= len(all) {
		results = []SemanticResult{}
	}
	if len(results) > limit {
		results = results[:limit]
	}
	h.attachRecordings(r.Context(), results)
	h.attachCaptions(r.Context(), results)
	// Описание машины — после подписей: это отдельный запрос по найденным
	// событиям, и делать его раньше, чем список сокращён до страницы,
	// значило бы читать метаданные сотен отброшенных событий.
	h.attachVehicle(r.Context(), results)

	// Пустые фильтры отдаём пустыми массивами, а не null: интерфейс
	// обращается к длине и рисовал бы чипы по null как по ошибке.
	parsedClasses := search.Classes
	if parsedClasses == nil {
		parsedClasses = []string{}
	}
	parsedColors := search.Colors
	if parsedColors == nil {
		parsedColors = []string{}
	}
	parsedVehicle := search.Vehicle
	if parsedVehicle == nil {
		parsedVehicle = []string{}
	}

	// Считаем не «или/или», а по существу: сколько кадров прошло по вектору
	// (у них есть сходство) и сколько по точным признакам. Один и тот же кадр
	// может совпасть и так, и так — тогда он в обеих цифрах, иначе счётчик
	// «по смыслу: 0» врёт при живом сравнении.
	vectorCount, lexicalCount, speechCount := 0, 0, 0
	for _, item := range all {
		if item.Score > 0 {
			vectorCount++
		}
		if item.Lexical {
			lexicalCount++
		}
		if item.ObjectClass == "speech" {
			speechCount++
		}
	}

	diag := searchDiagnostics{
		Engine:          parsedBy,
		ParseError:      parseErr,
		ParseMs:         parseSpent.Milliseconds(),
		TotalMs:         time.Since(requestStarted).Milliseconds(),
		Threshold:       minScore,
		WindowEvents:    stats.events,
		EventsWithVec:   stats.withVectors,
		Compared:        stats.compared,
		BestScore:       stats.bestScore,
		VectorHits:      vectorCount,
		LexicalHits:     lexicalCount,
		SpeechHits:      speechCount,
		ColorRelaxed:    colorRelaxed,
		LLMRetryAfterMs: h.llmRetryAfterMs(),
	}
	diag.Reasons = explainEmpty(diag, parsedClasses, parsedColors, parsedVehicle, byName)

	writeJSON(w, http.StatusOK, map[string]any{
		"query":           query,
		"model":           model,
		"total":           total,
		"offset":          offset,
		"color_relaxed":   colorRelaxed,
		"vehicle_relaxed": vehicleRelaxed,
		"parsed_by":       parsedBy,
		"parsed": map[string]any{
			"classes": parsedClasses,
			"colors":  parsedColors,
			"vehicle": parsedVehicle,
		},
		"diagnostics": diag,
		"results":     results,
	})
}

// searchDiagnostics — почему поиск нашёл то, что нашёл (или ничего).
//
// Пустая выдача без объяснения выглядит как поломка: оператор не знает,
// то ли в кадре ничего не было, то ли модель не ответила, то ли векторов
// за период нет. Поэтому сервер отдаёт цифры и готовые фразы-подсказки.
type searchDiagnostics struct {
	// Engine — чем разобрана фраза: llm или dictionary.
	Engine string `json:"engine"`
	// ParseError — текст ошибки модели, если разбор ушёл на словарь.
	ParseError string `json:"parse_error,omitempty"`
	// ParseMs — сколько занял разбор фразы.
	ParseMs int64 `json:"parse_ms"`
	// TotalMs — сколько занял весь запрос.
	TotalMs int64 `json:"total_ms"`
	// Threshold — порог сходства, с которым сравнивали.
	Threshold float32 `json:"threshold"`
	// WindowEvents — событий в выбранном периоде.
	WindowEvents int `json:"window_events"`
	// EventsWithVec — из них с вектором кадра.
	EventsWithVec int `json:"events_with_vectors"`
	// Compared — сколько векторов реально сравнили.
	Compared int `json:"compared"`
	// BestScore — лучшее сходство среди сравнённых (0 — сравнения не было).
	BestScore float32 `json:"best_score"`
	// VectorHits/LexicalHits — сколько кадров дала каждая часть выдачи.
	VectorHits  int `json:"vector_hits"`
	LexicalHits int `json:"lexical_hits"`
	// SpeechHits — сколько фраз нашлось по сказанным словам. Отдельно от
	// кадров: у речи нет ни снимка, ни вектора кадра, и в общем счётчике
	// она читалась бы как «нашлось «по смыслу».
	SpeechHits int `json:"speech_hits,omitempty"`
	// ColorRelaxed — поиск повторили без названного цвета.
	ColorRelaxed bool `json:"color_relaxed"`
	// LLMRetryAfterMs — сколько ещё ждать перед новой попыткой модели
	// (работает предохранитель после таймаута).
	LLMRetryAfterMs int64 `json:"llm_retry_after_ms,omitempty"`
	// Reasons — коды объяснений (lang.model_down, window.empty, ...).
	// Коды, а не готовые фразы: интерфейс переводит их на свой язык,
	// а цифры для подстановки лежат в соседних полях.
	Reasons []string `json:"reasons,omitempty"`
}

// windowStats — цифры по окну поиска.
type windowStats struct {
	events      int
	withVectors int
	compared    int
	bestScore   float32
}

// windowDiagnostics считает статистику окна: сколько событий, у скольких
// есть вектор и какое лучшее сходство. Ошибки не валят поиск — диагностика
// вспомогательная, и без неё выдача остаётся рабочей.
func (h *ArchiveSearchHandler) windowDiagnostics(ctx context.Context,
	from, to time.Time, cameras []uuid.UUID, model string, queryVector []float32,
	minScore float32) windowStats {
	var stats windowStats
	if h.db == nil {
		return stats
	}

	countQuery := `
		SELECT count(*), count(em.event_id)
		FROM detection_events e
		LEFT JOIN event_embeddings em ON em.event_id = e.id AND em.model = $3
		WHERE e.timestamp >= $1 AND e.timestamp < $2`
	args := []any{from.UTC(), to.UTC(), model}
	if cameras != nil {
		countQuery += " AND e.camera_id = ANY($4::uuid[])"
		args = append(args, cameras)
	}
	if err := h.db.QueryRow(ctx, countQuery, args...).
		Scan(&stats.events, &stats.withVectors); err != nil {
		return stats
	}
	if stats.withVectors == 0 || len(queryVector) == 0 {
		return stats
	}

	// Лучшее сходство ищем отдельно и всегда, даже когда выдача пустая:
	// именно эта цифра объясняет «порог слишком высок».
	bestQuery := `
		SELECT 1 - (em.vec <=> $3::vector) AS cos
		FROM event_embeddings em
		JOIN detection_events e ON e.id = em.event_id
		WHERE e.timestamp >= $1 AND e.timestamp < $2
		  AND em.model = $4 AND em.vec IS NOT NULL`
	bestArgs := []any{from.UTC(), to.UTC(), vector.Format(queryVector), model}
	if cameras != nil {
		bestQuery += " AND e.camera_id = ANY($5::uuid[])"
		bestArgs = append(bestArgs, cameras)
	}
	bestQuery += " ORDER BY em.vec <=> $3::vector LIMIT 1"
	if err := h.db.QueryRow(ctx, bestQuery, bestArgs...).Scan(&stats.bestScore); err == nil {
		stats.compared = stats.withVectors
	}
	return stats
}

// llmRetryAfterMs — остаток паузы предохранителя модели в миллисекундах.
func (h *ArchiveSearchHandler) llmRetryAfterMs() int64 {
	until, _ := h.llmBlocked()
	if until.IsZero() {
		return 0
	}
	return time.Until(until).Milliseconds()
}

// explainEmpty собирает фразы о том, почему выдача такая, какая есть.
//
// Пишем только то, что действительно объясняет ситуацию: пустые причины
// хуже, чем никаких, — оператор перестаёт читать подсказки.
func explainEmpty(d searchDiagnostics, classes, colors, vehicle []string, byName bool) []string {
	reasons := make([]string, 0, 5)

	if d.Engine != "llm" && d.ParseError != "" {
		reasons = append(reasons, "lang.model_down")
	}
	if d.WindowEvents == 0 {
		reasons = append(reasons, "window.empty")
	} else if d.EventsWithVec == 0 {
		reasons = append(reasons, "window.no_vectors")
	}
	if d.VectorHits == 0 && d.LexicalHits == 0 {
		if d.BestScore > 0 && d.BestScore < d.Threshold {
			reasons = append(reasons, "below.threshold")
		}
		if d.Engine == "dictionary" && len(classes) == 0 && len(colors) == 0 && len(vehicle) == 0 {
			reasons = append(reasons, "parse.nothing")
		}
		if byName {
			reasons = append(reasons, "byname.none")
		}
		if len(vehicle) > 0 {
			// Марка и модель есть в запросе, а кадров нет: движок mm2
			// узнаёт марку только у части событий с номером, и его
			// таблица пар (1234) не покрывает весь парк.
			reasons = append(reasons, "vehicle.none")
		}
	}
	if d.WindowEvents > 0 && d.EventsWithVec == 0 && d.LexicalHits > 0 {
		// Словарь нашёл кадры, а смысловая часть пуста — так и должно быть,
		// но об этом стоит сказать один раз.
		reasons = append(reasons, "vectors.missing")
	}
	return reasons
}

// archiveObjectClasses — классы объектов, которые понимает детектор.
//
// Список без plate и face: это типы событий, а не объекты на кадре.
// Используется для проверки ответа модели: она не должна придумывать
// «велосипедиста» или «фургон с надписью», которых в базе нет.
var archiveObjectClasses = []string{
	"person", "car", "truck", "bus", "motorcycle", "bicycle", "cat", "dog", "bird",
}

// archiveColorNames возвращает допустимые имена цветов из словаря.
func archiveColorNames() []string {
	names := make([]string, 0, len(archiveColorWords))
	for _, color := range archiveColorWords {
		names = append(names, color.name)
	}
	return names
}

// normalizeVocab оставляет только допустимые значения, приводит их к
// нижнему регистру и убирает повторы.
func normalizeVocab(values, allowed []string) []string {
	known := make(map[string]bool, len(allowed))
	for _, value := range allowed {
		known[value] = true
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if !known[value] || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// parseQuery разбирает запрос моделью, если она настроена.
//
// Возвращает разобранный запрос и источник разбора: llm или dictionary.
// Источник нужен интерфейсу, чтобы честно показать, как понят запрос, и
// нам — чтобы видеть в журнале, когда модель отвечает мусором.
func (h *ArchiveSearchHandler) parseQuery(ctx context.Context, query string) (archiveSearch, string) {
	search, source, _, _ := h.parseQueryDetailed(ctx, query)
	return search, source
}

// parseQueryDetailed — то же, но с подробностями: чем разобрана фраза,
// сколько это заняло и почему модель не ответила. Подробности уходят в
// интерфейс: оператор должен видеть, что поиск ушёл на словарь, а не
// гадать, почему «по смыслу» ничего не нашлось.
func (h *ArchiveSearchHandler) parseQueryDetailed(ctx context.Context,
	query string) (archiveSearch, string, string, time.Duration) {
	byDictionary := parseArchiveSearch(query)
	started := time.Now()
	if !h.llm.Enabled() || strings.TrimSpace(query) == "" {
		return byDictionary, "dictionary", "", 0
	}

	// Кэш проверяем после словаря: словарь дешёвый, а кэш нужен только
	// чтобы не дёргать модель повторно.
	if cached, ok := h.cachedParseResult(query); ok {
		return cached.search, cached.source, "", 0
	}

	// Предохранитель: модель недавно не ответила — не ждём снова.
	if until, lastErr := h.llmBlocked(); !until.IsZero() {
		return byDictionary, "dictionary", lastErr, 0
	}

	parsed, err := h.llm.ParseQuery(ctx, query)
	if err != nil {
		// Модель — ускоритель, а не условие работы: поиск продолжается
		// по словарю.
		log.Warn().Err(err).Str("query", query).Msg("модель не разобрала запрос, работает словарь")
		h.blockLLM(err)
		return byDictionary, "dictionary", err.Error(), time.Since(started)
	}
	h.resetLLMBlock()

	classes := normalizeVocab(parsed.Classes, archiveObjectClasses)
	colors := normalizeVocab(parsed.Colors, archiveColorNames())
	// Марку и модель модель переводит в латиницу: в метаданных они так и
	// хранятся, и запрос «тойота камри» иначе не совпадёт ни с чем.
	vehicle := normalizeVehicleWords(parsed.Vehicle)
	if len(classes) == 0 && len(colors) == 0 && len(vehicle) == 0 {
		// Модель не добавила ничего, чего не нашёл словарь: не выдаём
		// словарь за работу модели.
		return byDictionary, "dictionary", "", time.Since(started)
	}

	merged := byDictionary
	if len(classes) > 0 {
		merged.Classes = classes
	}
	if len(colors) > 0 {
		merged.Colors = colors
	}
	if len(vehicle) > 0 {
		merged.Vehicle = vehicle
	}
	h.storeParseResult(query, merged, "llm")
	return merged, "llm", "", time.Since(started)
}

// Базовые паузы предохранителя модели: 2 минуты после первой неудачи,
// дальше вдвое дольше, но не больше пятнадцати минут.
const (
	llmRetryBase = 2 * time.Minute
	llmRetryMax  = 15 * time.Minute
)

// llmBlocked сообщает, действует ли предохранитель, и текст последней
// ошибки для интерфейса.
func (h *ArchiveSearchHandler) llmBlocked() (time.Time, string) {
	h.llmMu.Lock()
	defer h.llmMu.Unlock()
	if h.llmDownUntil.IsZero() || time.Now().After(h.llmDownUntil) {
		return time.Time{}, ""
	}
	return h.llmDownUntil, h.llmLastError
}

// blockLLM включает предохранитель после отказа модели.
//
// Пауза растёт с каждой неудачей подряд: на процессоре модель отвечает
// минутами, и повторять попытку каждые две минуты — значит снова и снова
// заставлять оператора ждать таймаут.
func (h *ArchiveSearchHandler) blockLLM(err error) {
	h.llmMu.Lock()
	defer h.llmMu.Unlock()
	h.llmFailures++
	pause := llmRetryBase << (h.llmFailures - 1)
	if pause > llmRetryMax {
		pause = llmRetryMax
	}
	h.llmDownUntil = time.Now().Add(pause)
	if err != nil {
		h.llmLastError = err.Error()
	}
}

// resetLLMBlock снимает предохранитель: модель снова ответила.
func (h *ArchiveSearchHandler) resetLLMBlock() {
	h.llmMu.Lock()
	defer h.llmMu.Unlock()
	h.llmDownUntil = time.Time{}
	h.llmLastError = ""
	h.llmFailures = 0
}

// queryIsReferenceName — совпадает ли запрос с именем из справочника.
//
// Сравнение точное (регистр не важен): «Катя» — имя, «человек в красном» —
// не имя. Так «когда видели Катю» отвечает списком её кадров по времени,
// а не подборкой похожих сцен.
func (h *ArchiveSearchHandler) queryIsReferenceName(ctx context.Context, query string) bool {
	q := strings.TrimSpace(query)
	if q == "" || h.db == nil {
		return false
	}
	var found bool
	// Сравнение «содержит»: в справочнике записано «Иванов И.И.», а
	// оператор спрашивает «Иванов». Точное совпадение здесь не годится.
	pattern := "%" + q + "%"
	err := h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM known_faces WHERE enabled AND name ILIKE $1)
		    OR EXISTS (SELECT 1 FROM known_plates
		               WHERE enabled AND owner <> '' AND owner ILIKE $1)`, pattern).Scan(&found)
	if err != nil {
		return false
	}
	return found
}

// cachedParseResult достаёт разбор из кэша.
func (h *ArchiveSearchHandler) cachedParseResult(query string) (cachedParse, bool) {
	h.parseMu.Lock()
	defer h.parseMu.Unlock()
	cached, ok := h.parseCache[query]
	return cached, ok
}

// storeParseResult запоминает разбор запроса.
//
// Ограничение простое: при переполнении кэш очищается целиком. Запросов
// у оператора десятки, а не тысячи, и вытеснять по одному смысла нет.
func (h *ArchiveSearchHandler) storeParseResult(query string, search archiveSearch, source string) {
	h.parseMu.Lock()
	defer h.parseMu.Unlock()
	if h.parseCache == nil {
		h.parseCache = make(map[string]cachedParse)
	}
	if len(h.parseCache) >= 512 {
		h.parseCache = make(map[string]cachedParse)
	}
	h.parseCache[query] = cachedParse{search: search, source: source}
}

// fuseResults объединяет векторную и точную выдачу.
//
// Recriprocal Rank Fusion: итоговый вес события — сумма 1/(k + место) по
// тем спискам, где оно встретилось. Простое и устойчивое решение: не нужно
// приводить косинус и совпадение по классу к одной шкале (они несравнимы),
// а событие, найденное обоими способами, честно поднимается наверх.
func fuseResults(vectorHits, lexicalHits []SemanticResult, limit int) []SemanticResult {
	const rrfK = 60.0

	merged := make(map[string]*SemanticResult, len(vectorHits)+len(lexicalHits))
	weights := make(map[string]float64, len(vectorHits)+len(lexicalHits))

	add := func(hits []SemanticResult) {
		for rank, hit := range hits {
			entry, known := merged[hit.EventID]
			if !known {
				item := hit
				merged[hit.EventID] = &item
			} else {
				// Событие нашлось двумя способами: сохраняем более полные
				// данные, а не первый попавшийся набор.
				if entry.SnapshotPath == "" {
					entry.SnapshotPath = hit.SnapshotPath
				}
				if entry.Color == "" {
					entry.Color = hit.Color
				}
				if hit.Score > entry.Score {
					entry.Score = hit.Score
				}
				entry.Lexical = entry.Lexical || hit.Lexical
			}
			weights[hit.EventID] += 1.0 / (rrfK + float64(rank+1))
		}
	}
	add(vectorHits)
	add(lexicalHits)

	ids := make([]string, 0, len(merged))
	for id := range merged {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if weights[ids[i]] != weights[ids[j]] {
			return weights[ids[i]] > weights[ids[j]]
		}
		// При равном весе — более свежее событие выше.
		return merged[ids[i]].Timestamp > merged[ids[j]].Timestamp
	})
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}

	results := make([]SemanticResult, 0, len(ids))
	for _, id := range ids {
		results = append(results, *merged[id])
	}
	return results
}

// exactFirst поднимает наверх события, найденные по точным признакам.
//
// RRF считает вес по месту в списке и не знает, что «совпало по классу,
// цвету или марке» — однозначный факт, а «косинус 0.25» — догадка CLIP.
// Из-за равенства весов точное попадание стояло рядом с десятками
// «похожих» кадров: «тойота камри» показывала Toyota Camry второй, а первой —
// человека с 25% сходства. Внутри каждой группы порядок RRF сохраняется.
func exactFirst(hits []SemanticResult) []SemanticResult {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Lexical != hits[j].Lexical {
			return hits[i].Lexical
		}
		return plateMatchRank(hits[i].PlateMatch) > plateMatchRank(hits[j].PlateMatch)
	})
	return hits
}

// Ступени совпадения номера: от точного к похожему. Идут в выдаче именно
// в этом порядке — оператор должен видеть, где номер совпал целиком, а где
// только похож.
const (
	plateMatchExact = "exact"
	plateMatchCore  = "core"
	plateMatchFuzzy = "fuzzy"
)

// plateMatchRank — вес совпадения номера для сортировки выдачи.
func plateMatchRank(match string) int {
	switch match {
	case plateMatchExact:
		return 3
	case plateMatchCore:
		return 2
	case plateMatchFuzzy:
		return 1
	}
	return 0
}

// plateMatchKind определяет, насколько точно номер события совпал с запросом.
//
// Три ступени, и все три нужны из-за OCR: он путает цифры региона чаще
// всего (K136TK147, K136TK74, K136TK16 — один автомобиль), а иногда и
// букву. По телу номера находится второе, по похожести — третье, но
// похожесть ловит и чужие номера, поэтому она последняя в списке.
func plateMatchKind(plateText, want, core string, similarity float64) string {
	if want == "" {
		return ""
	}
	got := textsearch.PlateNorm(plateText)
	switch {
	case got == "":
		return ""
	case got == want:
		return plateMatchExact
	case core != "" && strings.HasPrefix(got, core):
		return plateMatchCore
	case similarity >= plateFuzzyThreshold:
		return plateMatchFuzzy
	}
	return ""
}

// pgTrgmReady сообщает, есть ли в базе расширение pg_trgm.
//
// Оно нужно только для поиска похожих номеров. Без него поиск по номеру
// работает точно — как раньше, только без похожести: на установке без
// расширения запрос не должен падать.
func (h *ArchiveSearchHandler) pgTrgmReady(ctx context.Context) bool {
	h.trgmOnce.Do(func() {
		var exists bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')
		`).Scan(&exists); err != nil {
			log.Warn().Err(err).Msg("не удалось проверить расширение pg_trgm")
			return
		}
		h.trgmOK = exists
	})
	return h.trgmOK
}

// pgVectorDims — размерность вектора текущей модели (ViT-B-32).
//
// Колонка pgvector объявлена как vector(512). Запрос другой длины база не
// примет, поэтому для неё остаётся путь сравнения в памяти.
const pgVectorDims = 512

// vectorHits возвращает векторную выдачу: события, похожие на запрос.
//
// Основной путь — pgvector: косинус и сортировка в базе, индекса HNSW
// хватает на окно в месяцы. Запасной — перебор кандидатов в памяти: так
// работают установки, ещё не перешедшие на образ с расширением, и поиск
// не ломается, если индекс не построен.
func (h *ArchiveSearchHandler) vectorHits(ctx context.Context,
	from, to time.Time, cameras []uuid.UUID, model string, queryVector []float32,
	search archiveSearch, minScore float32, perCamera searchThresholds,
	calibrated bool, scale, bias float64, want int,
) ([]SemanticResult, error) {
	if h.pgVectorReady(ctx) && len(queryVector) == pgVectorDims {
		hits, err := h.pgVectorHits(ctx, from, to, cameras, model, queryVector,
			search, minScore, perCamera, calibrated, scale, bias, want)
		if err == nil && len(hits) > 0 {
			return hits, nil
		}
		if err != nil {
			// Отказ pgvector не должен лишать оператора результатов: падение
			// сводится к более медленному пути, а не к ошибке поиска.
			log.Warn().Err(err).Msg("поиск через pgvector не удался, перехожу на сравнение в памяти")
		}
		// Пустая выдача — не всегда «ничего похожего». Векторы, записанные
		// до появления pgvector, лежат только в bytea, пока их не перенёс
		// досчёт. Поэтому проверяем ещё и память: это один запрос, зато
		// поиск по старой части архива не выглядит пустым.
	}

	candidates, err := h.candidates(ctx, from, to, cameras, model)
	if err != nil {
		return nil, err
	}

	hits := make([]SemanticResult, 0, 64)
	for _, candidate := range candidates {
		// Названный класс и цвет — жёсткие условия и для векторов: «красная
		// машина» не должна выдавать красного человека, даже если CLIP
		// считает кадр похожим.
		if len(search.Classes) > 0 && !containsValue(search.Classes, candidate.objectClass) {
			continue
		}
		if len(search.Colors) > 0 && !containsValue(search.Colors, candidate.color) {
			continue
		}
		// Марка и модель — тоже жёстко: вектор машины не несёт марки, и
		// без проверки «шкода октавия» выдавала бы любые машины.
		if len(search.Vehicle) > 0 && !vehicleTextMatches(candidate.vehicle, search.Vehicle) {
			continue
		}
		cos := vector.Cosine(queryVector, candidate.vector)
		score := cos
		if calibrated {
			score = float32(sigmoid(scale*float64(cos) + bias))
		}
		if score < perCamera.threshold(candidate.cameraID, minScore) {
			continue
		}
		hits = append(hits, SemanticResult{
			EventID:      candidate.eventID,
			CameraID:     candidate.cameraID,
			CameraName:   candidate.cameraName,
			Timestamp:    candidate.timestamp.In(localZone()).Format(time.RFC3339),
			ObjectClass:  candidate.objectClass,
			Color:        candidate.color,
			Score:        score,
			SnapshotPath: candidate.snapshotPath,
		})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > want {
		hits = hits[:want]
	}
	return hits, nil
}

// pgVectorHits ищет ближайшие векторы средствами базы.
//
// Класс и цвет отсекаются в SQL до ранжирования: это и точнее (CLIP цвет
// путает), и дешевле — индекс ищет уже внутри подходящего подмножества.
func (h *ArchiveSearchHandler) pgVectorHits(ctx context.Context,
	from, to time.Time, cameras []uuid.UUID, model string, queryVector []float32,
	search archiveSearch, minScore float32, perCamera searchThresholds,
	calibrated bool, scale, bias float64, want int,
) ([]SemanticResult, error) {
	query := `
		SELECT e.id, e.camera_id, COALESCE(c.name, ''), e.timestamp,
		       e.object_class, COALESCE(e.metadata->>'color', ''),
		       COALESCE(e.snapshot_path, ''),
		       1 - (em.vec <=> $4::vector) AS cos
		FROM event_embeddings em
		JOIN detection_events e ON e.id = em.event_id
		LEFT JOIN cameras c ON c.id = e.camera_id
		WHERE e.timestamp >= $1 AND e.timestamp < $2
		  AND em.model = $3 AND em.vec IS NOT NULL`
	args := []any{from.UTC(), to.UTC(), model, vector.Format(queryVector)}
	next := 5

	if cameras != nil {
		query += fmt.Sprintf(" AND e.camera_id = ANY($%d::uuid[])", next)
		args = append(args, cameras)
		next++
	}
	if len(search.Classes) > 0 {
		query += fmt.Sprintf(" AND e.object_class = ANY($%d::text[])", next)
		args = append(args, search.Classes)
		next++
	}
	if len(search.Colors) > 0 {
		query += " AND " + colorMatchCondition("e.", next)
		args = append(args, search.Colors)
		next++
	}
	if len(search.Vehicle) > 0 {
		// Марка или модель — жёсткое условие и для векторов: CLIP про
		// «тойота камри» ничего не знает, и без него выдача заполняется
		// любыми машинами с сходством 25–30%.
		if vehicleCond, vehicleArgs, vehicleNext := vehicleMatchCondition("e.", search.Vehicle, next); vehicleCond != "" {
			query += " AND " + vehicleCond
			args = append(args, vehicleArgs...)
			next = vehicleNext
		}
	}

	// Порядок по расстоянию: pgvector использует HNSW-индекс только когда
	// сортировка идёт ровно по оператору <=> без выражений вокруг.
	query += fmt.Sprintf(" ORDER BY em.vec <=> $4::vector LIMIT %d", want)

	rows, err := h.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]SemanticResult, 0, want)
	for rows.Next() {
		var (
			hit SemanticResult
			ts  time.Time
			cos float64
		)
		if scanErr := rows.Scan(&hit.EventID, &hit.CameraID, &hit.CameraName, &ts,
			&hit.ObjectClass, &hit.Color, &hit.SnapshotPath, &cos); scanErr != nil {
			log.Warn().Err(scanErr).Msg("не удалось прочитать результат pgvector")
			continue
		}
		score := float32(cos)
		if calibrated {
			score = float32(sigmoid(scale*cos + bias))
		}
		if score < perCamera.threshold(hit.CameraID, minScore) {
			continue
		}
		hit.Timestamp = ts.In(localZone()).Format(time.RFC3339)
		hit.Score = score
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// pgVectorReady сообщает, есть ли в базе колонка pgvector.
func (h *ArchiveSearchHandler) pgVectorReady(ctx context.Context) bool {
	h.vecOnce.Do(func() {
		var exists bool
		err := h.db.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'event_embeddings' AND column_name = 'vec'
			)`).Scan(&exists)
		if err != nil {
			log.Warn().Err(err).Msg("не удалось проверить колонку pgvector")
			return
		}
		h.vecOK = exists
		if exists {
			log.Info().Msg("поиск по смыслу использует pgvector")
		}
	})
	return h.vecOK
}

// searchThresholds — пороги поиска по смыслу, заданные на камеру.
//
// Ключ — UUID камеры строкой: в выдаче камера приходит строкой, и
// переводить её в UUID на каждой строке незачем.
type searchThresholds map[string]float32

// threshold возвращает порог для камеры или общий, если камера его не
// задавала.
func (s searchThresholds) threshold(cameraID string, fallback float32) float32 {
	if v, ok := s[cameraID]; ok {
		return v
	}
	return fallback
}

// cameraSearchThresholds читает пороги поиска по камерам.
//
// Ошибка не валит поиск: без переопределений он работает по общему порогу,
// то есть ровно так, как до появления настройки.
func (h *ArchiveSearchHandler) cameraSearchThresholds(ctx context.Context) searchThresholds {
	if h.db == nil {
		return nil
	}
	overrides, err := postgres.CameraThresholdOverrides(ctx, h.db)
	if err != nil {
		log.Warn().Err(err).Msg("поиск по смыслу: не удалось прочитать пороги по камерам")
		return nil
	}
	out := make(searchThresholds, len(overrides))
	for id, over := range overrides {
		if over.Search != nil {
			out[id.String()] = float32(*over.Search)
		}
	}
	return out
}

// semanticCandidate — событие с вектором, ещё без оценки.
type semanticCandidate struct {
	eventID      string
	cameraID     string
	cameraName   string
	timestamp    time.Time
	objectClass  string
	snapshotPath string
	color        string
	// vehicle — марка и модель строкой («toyota camry»): по ним векторная
	// выдача отсекается так же, как по классу и цвету.
	vehicle string
	vector  []float32
}

// vehicleTextMatches сообщает, есть ли каждое слово марки/модели в строке
// признаков машины.
//
// Сравнение то же, что в SQL (ILIKE '%слово%'): слова проверяются по
// отдельности, чтобы «шкода октавия» не искалась одной подстрокой.
func vehicleTextMatches(vehicle string, words []string) bool {
	text := strings.ToLower(vehicle)
	for _, word := range words {
		if !strings.Contains(text, strings.ToLower(word)) {
			return false
		}
	}
	return true
}

// candidates читает события окна вместе с их векторами.
//
// Ограничение по модели обязательно: после смены модели в базе окажутся
// векторы разных пространств, и сравнение их между собой дало бы случайные
// числа, неотличимые от результата.
func (h *ArchiveSearchHandler) candidates(
	ctx context.Context, from, to time.Time, cameras []uuid.UUID, model string,
) ([]semanticCandidate, error) {
	query := `
		SELECT e.id, e.camera_id, COALESCE(c.name, ''), e.timestamp,
		       e.object_class, COALESCE(e.snapshot_path, ''),
		       COALESCE(e.metadata->>'color', ''),
		       COALESCE(e.metadata->>'vehicle_make', '') || ' ' ||
		       COALESCE(e.metadata->>'vehicle_model', ''), em.vector
		FROM detection_events e
		JOIN event_embeddings em ON em.event_id = e.id
		LEFT JOIN cameras c ON c.id = e.camera_id
		WHERE e.timestamp >= $1 AND e.timestamp < $2 AND em.model = $3`
	args := []any{from.UTC(), to.UTC(), model}

	if cameras != nil {
		query += ` AND e.camera_id = ANY($4::uuid[])`
		args = append(args, cameras)
	}
	// Порядок по времени, а не по сходству: сходство считаем в Go, а
	// ограничение защищает память от запроса за месяц по всем камерам.
	query += ` ORDER BY e.timestamp LIMIT 50000`

	rows, err := h.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	candidates := make([]semanticCandidate, 0, 256)
	for rows.Next() {
		var (
			candidate semanticCandidate
			raw       []byte
		)
		if scanErr := rows.Scan(&candidate.eventID, &candidate.cameraID, &candidate.cameraName,
			&candidate.timestamp, &candidate.objectClass, &candidate.snapshotPath,
			&candidate.color, &candidate.vehicle, &raw); scanErr != nil {
			log.Warn().Err(scanErr).Msg("не удалось прочитать вектор события")
			continue
		}
		candidate.vector = vector.Decode(raw)
		if len(candidate.vector) == 0 {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// attachRecordings проставляет ссылку на запись для найденных событий.
//
// Один запрос на все результаты, а не по одному на каждое событие: иначе
// сорок результатов — сорок обращений к базе.
func (h *ArchiveSearchHandler) attachRecordings(ctx context.Context, results []SemanticResult) {
	if len(results) == 0 {
		return
	}

	ids := make([]uuid.UUID, 0, len(results))
	for _, result := range results {
		if id, err := uuid.Parse(result.EventID); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}

	// Запись ищем и для событий речи: они лежат в другой таблице, но клип
	// вокруг произнесённой фразы — такой же ответ на вопрос «где это было».
	rows, err := h.db.Query(ctx, `
		SELECT e.id, r.id
		FROM detection_events e
		JOIN recordings r ON r.camera_id = e.camera_id
		     AND e.timestamp >= r.start_time AND e.timestamp < r.end_time
		WHERE e.id = ANY($1::uuid[])
		UNION ALL
		SELECT a.id, r.id
		FROM audio_events a
		JOIN recordings r ON r.camera_id = a.camera_id
		     AND a.timestamp >= r.start_time AND a.timestamp < r.end_time
		WHERE a.id = ANY($1::uuid[])`, ids)
	if err != nil {
		// Без ссылки на клип результат всё равно полезен: снимок события
		// есть, и оператор увидит кадр.
		log.Warn().Err(err).Msg("не удалось сопоставить события с записями")
		return
	}
	defer rows.Close()

	byEvent := make(map[string]string, len(results))
	for rows.Next() {
		var eventID, recordingID string
		if scanErr := rows.Scan(&eventID, &recordingID); scanErr == nil {
			byEvent[eventID] = recordingID
		}
	}
	for i := range results {
		results[i].RecordingID = byEvent[results[i].EventID]
	}
}

// attachCaptions проставляет описания кадров найденным событиям.
//
// Один запрос на всю страницу, как и с записями: иначе сорок результатов —
// сорок обращений к базе. Подписи есть не у всех событий (модель может быть
// выключена или не успела) — это нормально, поле остаётся пустым.
func (h *ArchiveSearchHandler) attachCaptions(ctx context.Context, results []SemanticResult) {
	if len(results) == 0 {
		return
	}

	ids := make([]uuid.UUID, 0, len(results))
	for _, result := range results {
		if id, err := uuid.Parse(result.EventID); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT event_id, text FROM event_captions
		WHERE event_id = ANY($1::uuid[])`, ids)
	if err != nil {
		// Без описания результат всё равно полезен: класс, цвет и снимок есть.
		log.Debug().Err(err).Msg("не удалось прочитать описания событий")
		return
	}
	defer rows.Close()

	byEvent := make(map[string]string, len(results))
	for rows.Next() {
		var eventID, text string
		if scanErr := rows.Scan(&eventID, &text); scanErr == nil {
			byEvent[eventID] = text
		}
	}
	for i := range results {
		// Только если описание нашлось: у события речи в Caption уже лежит
		// сама фраза, а в event_captions его нет — пустая строка стёрла бы
		// текст, по которому фраза и нашлась.
		if text, ok := byEvent[results[i].EventID]; ok {
			results[i].Caption = text
		}
	}
}

// vectorForEvent достаёт сохранённый вектор события-образца.
//
// Нужен для кнопки «похожие»: оператор нашёл один кадр и хочет увидеть
// остальные такие же. Вектор уже посчитан, поэтому модель не нужна вовсе —
// поиск работает даже когда она занята.
func (h *ArchiveSearchHandler) vectorForEvent(
	ctx context.Context, eventID string, cameras []uuid.UUID,
) ([]float32, string, error) {
	id, err := uuid.Parse(eventID)
	if err != nil {
		return nil, "", err
	}

	query := `
		SELECT em.model, em.vector
		FROM event_embeddings em
		JOIN detection_events e ON e.id = em.event_id
		WHERE em.event_id = $1`
	args := []any{id}
	// Если событие-образец принадлежит чужой камере, ссылка не должна
	// открывать по нему весь архив.
	if cameras != nil {
		query += ` AND e.camera_id = ANY($2::uuid[])`
		args = append(args, cameras)
	}

	var (
		model string
		raw   []byte
	)
	if scanErr := h.db.QueryRow(ctx, query, args...).Scan(&model, &raw); scanErr != nil {
		return nil, "", scanErr
	}

	decoded := vector.Decode(raw)
	if len(decoded) == 0 {
		return nil, "", errors.New("empty vector")
	}
	return decoded, model, nil
}

// lexicalCandidates ищет события по точным признакам: класс, цвет, номер,
// имя из справочника.
//
// Порядок — от свежих к старым: для точного совпадения «когда» важнее,
// чем «насколько», а векторная часть выдачи всё равно добавляет свою
// оценку сходства.
func (h *ArchiveSearchHandler) lexicalCandidates(
	ctx context.Context, from, to time.Time, cameras []uuid.UUID,
	search archiveSearch, limit int,
) ([]SemanticResult, error) {
	if search.Query == "" {
		return nil, nil
	}

	args := []any{from.UTC(), to.UTC()}
	nextArg := 3

	cameraCondition := ""
	if cameras != nil {
		cameraCondition = ` AND e.camera_id = ANY($` + strconv.Itoa(nextArg) + `::uuid[])`
		args = append(args, cameras)
		nextArg++
	}

	condition, searchArgs := search.where("e.", nextArg)
	args = append(args, searchArgs...)
	nextArg += len(searchArgs)

	// Отдельно считаем, чем именно совпал кадр: точными признаками или
	// текстом подписи. Подпись — не факт, а описание, и оператор должен
	// видеть разницу: «нашлось по подписи» поверит меньше, чем «нашлось по
	// номеру».
	pattern := "%" + search.Query + "%"
	textArg := nextArg
	args = append(args, pattern)
	nextArg++
	captionArg := nextArg
	args = append(args, search.Query)
	nextArg++

	// Похожесть номера считает база (pg_trgm). Без расширения столбец не
	// нужен: совпадение по номеру остаётся точным.
	plateSimExpr := "0::real"
	if search.fuzzy && search.PlateNorm != "" {
		plateSimExpr = "similarity(COALESCE(e.metadata->>'plate_text', ''), $" +
			strconv.Itoa(nextArg) + ")"
		args = append(args, search.PlateNorm)
		nextArg++
	}

	query := `
		SELECT e.id, e.camera_id, COALESCE(c.name, ''), e.timestamp,
		       e.object_class, COALESCE(e.snapshot_path, ''),
		       COALESCE(e.metadata->>'color', ''),
		       COALESCE(e.matched_name, ''),
		       (COALESCE(e.object_class, '') ILIKE $` + strconv.Itoa(textArg) + `
		        OR COALESCE(e.matched_name, '') ILIKE $` + strconv.Itoa(textArg) + `
		        OR COALESCE(e.metadata->>'plate_text', '') ILIKE $` + strconv.Itoa(textArg) + `) AS text_hit,
		       EXISTS (SELECT 1 FROM event_captions ec WHERE ec.event_id = e.id
		               AND ec.fts @@ websearch_to_tsquery('russian', $` + strconv.Itoa(captionArg) + `)) AS caption_hit,
		       COALESCE(e.metadata->>'plate_text', '') AS plate_text,
		       ` + plateSimExpr + ` AS plate_sim
		FROM detection_events e
		LEFT JOIN cameras c ON c.id = e.camera_id
		WHERE e.timestamp >= $1 AND e.timestamp < $2` + cameraCondition + condition +
		` ORDER BY e.timestamp DESC LIMIT ` + strconv.Itoa(limit*3)

	rows, err := h.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]SemanticResult, 0, limit)
	for rows.Next() {
		var (
			hit                 SemanticResult
			timestamp           time.Time
			textHit, captionHit bool
			plateText           string
			plateSim            float64
		)
		if scanErr := rows.Scan(&hit.EventID, &hit.CameraID, &hit.CameraName, &timestamp,
			&hit.ObjectClass, &hit.SnapshotPath, &hit.Color,
			&hit.MatchedName, &textHit, &captionHit, &plateText, &plateSim); scanErr != nil {
			continue
		}
		hit.Timestamp = timestamp.In(localZone()).Format(time.RFC3339)
		hit.Lexical = true
		hit.PlateMatch = plateMatchKind(plateText, search.PlateNorm, search.PlateCore, plateSim)
		if hit.PlateMatch != "" {
			// Номер совпал по телу или по похожести — это тоже точный
			// признак, а не подпись: иначе такой кадр выглядел бы
			// найденным по описанию.
			textHit = true
		}
		// По подписи — только если точные признаки не совпали: кадр мог
		// совпасть и по классу, и по описанию сразу, и тогда честнее
		// считать его найденным по факту.
		hit.ByCaption = captionHit && !textHit
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Второй заход — по названиям марок и моделей без участия языковой
	// модели. Нужен ровно для случая «ищу шкода октавия, а в данных
	// Skoda Octavia»: SQL сравнивает строки буквально, и кириллица с
	// латиницей не сходится. Подробности — в vehicle_words.go.
	extra, extraErr := h.vehicleWordCandidates(ctx, from, to, cameras, search.Query, limit)
	if extraErr != nil {
		// Ошибка этого прохода не должна отменять уже найденное: поиск по
		// точным признакам и смыслу работает и без него.
		log.Warn().Err(extraErr).Msg("поиск: сравнение марок не удалось")
		return hits, nil
	}
	if len(extra) > 0 {
		known := make(map[string]bool, len(hits))
		for _, hit := range hits {
			known[hit.EventID] = true
		}
		for _, hit := range extra {
			if known[hit.EventID] {
				continue
			}
			hits = append(hits, hit)
			if len(hits) >= limit*3 {
				break
			}
		}
	}
	return hits, nil
}

// vehicleWordCandidates ищет события по названиям марок и моделей.
//
// Сравнение идёт в Go, а не в SQL: нужен перевод кириллицы в латиницу и
// сравнение «скелетов» слов (см. vehicle_words.go), а расширений для
// нечёткого поиска в базе нет и ставить их ради одной задачи не хочется.
// Цена — чтение окна событий с признаками машины и подписями: это сотни
// строк на диапазон в сутки, то есть доли миллисекунды на строку.
func (h *ArchiveSearchHandler) vehicleWordCandidates(
	ctx context.Context, from, to time.Time, cameras []uuid.UUID, queryText string, limit int,
) ([]SemanticResult, error) {
	words := make([]string, 0, 4)
	for _, word := range strings.Fields(queryText) {
		// Слова короче четырёх букв не сравниваем: «в», «на», «и» совпадут
		// со всем подряд и принесут весь архив.
		if len([]rune(word)) >= 4 {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return nil, nil
	}

	args := []any{from.UTC(), to.UTC()}
	cameraCondition := ""
	if cameras != nil {
		cameraCondition = ` AND e.camera_id = ANY($3::uuid[])`
		args = append(args, cameras)
	}

	rows, err := h.db.Query(ctx, `
		SELECT e.id, COALESCE(e.metadata->>'vehicle_make', ''),
		       COALESCE(e.metadata->>'vehicle_model', ''),
		       COALESCE(e.metadata->>'vehicle_body', ''),
		       COALESCE(ec.text, '')
		FROM detection_events e
		LEFT JOIN event_captions ec ON ec.event_id = e.id
		WHERE e.timestamp >= $1 AND e.timestamp < $2`+cameraCondition+`
		  AND ((e.metadata ? 'vehicle_make') OR ec.text IS NOT NULL)
		ORDER BY e.timestamp DESC
		LIMIT 3000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	matched := make([]uuid.UUID, 0, 8)
	seen := make(map[uuid.UUID]bool)
	for rows.Next() {
		var (
			id                          uuid.UUID
			makeName, model, body, text string
		)
		if scanErr := rows.Scan(&id, &makeName, &model, &body, &text); scanErr != nil {
			continue
		}
		if seen[id] {
			continue
		}
		ok := true
		for _, word := range words {
			if textsearch.VehicleWordsMatch(word, makeName) || textsearch.VehicleWordsMatch(word, model) ||
				textsearch.VehicleWordsMatch(word, body) || textsearch.VehicleTextMatches(word, text) {
				continue
			}
			ok = false
			break
		}
		if !ok {
			continue
		}
		seen[id] = true
		matched = append(matched, id)
		if len(matched) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, nil
	}

	// Полные данные найденных событий: тот же набор полей, что в основном
	// запросе, иначе результаты из двух проходов нельзя склеить.
	full, err := h.db.Query(ctx, `
		SELECT e.id, e.camera_id, COALESCE(c.name, ''), e.timestamp,
		       e.object_class, COALESCE(e.snapshot_path, ''),
		       COALESCE(e.metadata->>'color', ''),
		       COALESCE(e.matched_name, '')
		FROM detection_events e
		LEFT JOIN cameras c ON c.id = e.camera_id
		WHERE e.id = ANY($1::uuid[])
		ORDER BY e.timestamp DESC`, matched)
	if err != nil {
		return nil, err
	}
	defer full.Close()

	out := make([]SemanticResult, 0, len(matched))
	for full.Next() {
		var (
			hit       SemanticResult
			eventID   uuid.UUID
			timestamp time.Time
		)
		if scanErr := full.Scan(&eventID, &hit.CameraID, &hit.CameraName, &timestamp,
			&hit.ObjectClass, &hit.SnapshotPath, &hit.Color, &hit.MatchedName); scanErr != nil {
			continue
		}
		// EventID в результате — строка, как в JSON-ответе; в базе это uuid.
		hit.EventID = eventID.String()
		hit.Timestamp = timestamp.In(localZone()).Format(time.RFC3339)
		hit.Lexical = true
		// Найдено по названию марки или модели — это факт из метаданных,
		// а не догадка по описанию кадра.
		hit.ByCaption = false
		out = append(out, hit)
	}
	return out, full.Err()
}

// sigmoid переводит логит в вероятность.
func sigmoid(x float64) float64 {
	return 1 / (1 + math.Exp(-x))
}

// defaultMinScore — порог по умолчанию для конкретной модели.
//
// Калиброванный случай (модель отдала масштаб логита): 0.5 — «модель
// считает, что подходит чаще, чем нет».
//
// Некалиброванный — это поиск «похожих» по сохранённому вектору: там
// сравниваются две картинки, и работаем с косинусом. У SigLIP шкала
// косинуса та же, что у текста (маленькая), у CLIP — обычная.
func defaultMinScore(model string, calibrated bool) float32 {
	if calibrated {
		return 0.5
	}
	if strings.Contains(strings.ToLower(model), "siglip") {
		return 0.5
	}
	return 0.2
}

// containsValue сообщает, есть ли значение в списке.
func containsValue(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

// intersectCameras пересекает запрошенные камеры с разрешёнными.
//
// nil в любом из аргументов означает «без ограничений». Пустой непустой
// срез — «ни одной»: если запрошены только чужие камеры, результат пуст,
// и подменять его на «все» нельзя.
func intersectCameras(requested, allowed []uuid.UUID) []uuid.UUID {
	if allowed == nil {
		return requested
	}
	if requested == nil {
		return allowed
	}

	allowedSet := make(map[uuid.UUID]bool, len(allowed))
	for _, id := range allowed {
		allowedSet[id] = true
	}
	result := make([]uuid.UUID, 0, len(requested))
	for _, id := range requested {
		if allowedSet[id] {
			result = append(result, id)
		}
	}
	return result
}

// vehicleBrandAliases — как называть марку в терминах движка mm2.
//
// В таблице пар mm2 (1234 пары, 127 марок) нет ни «ВАЗ», ни «VAZ» — там
// «Lada». Языковая модель на «ваз 2110» уже отвечает lada (пример есть в
// задании), но её ответ не гарантия: словарь доводит самые частые русские
// названия, чтобы поиск не зависел от того, как модель перевела строку.
var vehicleBrandAliases = map[string]string{
	"ваз":     "lada",
	"vaz":     "lada",
	"лада":    "lada",
	"москвич": "moskvitch",
	"уаз":     "uaz",
}

// normalizeVehicleWords приводит марку и модель к тому виду, в котором их
// хранит движок атрибутики: латиница, нижний регистр.
//
// Перевод делает модель, а не мы: таблицы соответствий «камри» → «camry»
// не существует, и придумывать её — значит гарантированно отставать от
// списка моделей. Здесь остаются только частые русские названия марок,
// которых в таблице моделей нет под своим написанием.
func normalizeVehicleWords(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		word := strings.ToLower(strings.TrimSpace(item))
		if len([]rune(word)) < 2 {
			continue
		}
		if alias, ok := vehicleBrandAliases[word]; ok {
			word = alias
		}
		if _, ok := seen[word]; ok {
			continue
		}
		seen[word] = struct{}{}
		out = append(out, word)
	}
	return out
}
