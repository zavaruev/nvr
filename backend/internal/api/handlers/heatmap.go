package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/live"
)

// HeatmapHandler отдаёт тепловую карту камеры: где и сколько времени
// находятся люди.
type HeatmapHandler struct {
	db    *pgxpool.Pool
	guard *AccessGuard
}

func NewHeatmapHandler(db *pgxpool.Pool) *HeatmapHandler {
	return &HeatmapHandler{db: db}
}

// WithGuard подключает проверку доступа к камерам.
func (h *HeatmapHandler) WithGuard(guard *AccessGuard) *HeatmapHandler {
	h.guard = guard
	return h
}

// heatmapCell — одна клетка сетки в ответе.
type heatmapCell struct {
	X    int `json:"x"`
	Y    int `json:"y"`
	Hits int `json:"hits"`
}

// Get отдаёт тепловую карту камеры за период.
//
// Параметры: camera_id (обязателен), hours (по умолчанию сутки).
//
// Пустая карта — это ответ «данных нет», а не ошибка: на камере могли не
// включать детекцию или за период не было людей, и интерфейс должен
// говорить об этом словами, а не показывать пустой экран с ошибкой.
func (h *HeatmapHandler) Get(w http.ResponseWriter, r *http.Request) {
	cameraID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("camera_id")))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "camera_id — это UUID"})
		return
	}

	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if hours < 1 || hours > 24*90 {
		hours = 24
	}

	// Права те же, что на события: карта показывает, где бывают люди, и по
	// скрытой камере это такая же информация о них.
	if h.guard != nil && !h.guard.Allows(r, cameraID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}

	since := time.Now().Add(-time.Duration(hours) * time.Hour)

	cells, err := h.cells(r.Context(), cameraID, since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	max := 0
	total := 0
	for _, c := range cells {
		if c.Hits > max {
			max = c.Hits
		}
		total += c.Hits
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"camera_id": cameraID,
		"hours":     hours,
		"grid_w":    live.GridW,
		"grid_h":    live.GridH,
		"cells":     cells,
		"max":       max,
		"total":     total,
	})
}

// cells читает и прореживает клетки по зонам камеры.
//
// Зона и чёрные зоны вычитаются здесь, а не при записи: настройки зон
// меняются, а тепловая карта за прошлые сутки должна оставаться честной —
// иначе, нарисовав чёрную зону сегодня, оператор получил бы горячую точку
// там, где люди уже не ходят.
func (h *HeatmapHandler) cells(ctx context.Context, cameraID uuid.UUID, since time.Time) ([]heatmapCell, error) {
	// Предел периода — 90 дней, сетка 32×18, часов в сутках 24: даже в худшем
	// случае строк немного, и группировка в базе дешевле выгрузки по часам.
	rows, err := h.db.Query(ctx, `
		SELECT cell_x, cell_y, SUM(hits)::int
		FROM heatmap_cells
		WHERE camera_id = $1 AND bucket >= $2
		GROUP BY cell_x, cell_y
		HAVING SUM(hits) > 0
	`, cameraID, since.Truncate(time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	zone, ignoreZones := h.zones(ctx, cameraID)

	out := make([]heatmapCell, 0, live.GridW*live.GridH)
	for rows.Next() {
		var c heatmapCell
		if err := rows.Scan(&c.X, &c.Y, &c.Hits); err != nil {
			return nil, err
		}
		pt := map[string]float64{
			"x": (float64(c.X) + 0.5) / live.GridW,
			"y": (float64(c.Y) + 0.5) / live.GridH,
		}
		if len(zone) >= 3 && !pointInPolygon(pt, zone) {
			continue
		}
		ignored := false
		for _, z := range ignoreZones {
			if len(z) >= 3 && pointInPolygon(pt, z) {
				ignored = true
				break
			}
		}
		if ignored {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// zones читает зону слежения и чёрные зоны камеры.
//
// Ошибка чтения не должна ломать карту: без зон она просто честнее — весь
// кадр, — чем пустой экран.
func (h *HeatmapHandler) zones(ctx context.Context, cameraID uuid.UUID) (zone []map[string]float64, ignore [][]map[string]float64) {
	var rawZone, rawIgnore []byte
	err := h.db.QueryRow(ctx, `
		SELECT COALESCE(zone, '[]'::jsonb), COALESCE(ignore_zones, '[]'::jsonb)
		FROM detection_settings WHERE camera_id = $1
	`, cameraID).Scan(&rawZone, &rawIgnore)
	if err != nil {
		return nil, nil
	}
	_ = json.Unmarshal(rawZone, &zone)
	_ = json.Unmarshal(rawIgnore, &ignore)
	return zone, ignore
}

// pointInPolygon — попадание точки в многоугольник (алгоритм лучей).
//
// Повторяет проверку детектора: иначе карта и события разошлись бы в том,
// что считать «внутри зоны».
func pointInPolygon(pt map[string]float64, poly []map[string]float64) bool {
	n := len(poly)
	if n < 3 {
		return false
	}
	inside := false
	x, y := pt["x"], pt["y"]
	for i, j := 0, n-1; i < n; j, i = i, i+1 {
		xi, yi := poly[i]["x"], poly[i]["y"]
		xj, yj := poly[j]["x"], poly[j]["y"]
		if ((yi > y) != (yj > y)) && (x < (xj-xi)*(y-yi)/(yj-yi)+xi) {
			inside = !inside
		}
	}
	return inside
}
