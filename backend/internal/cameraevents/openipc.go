package cameraevents

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nvr/backend/internal/domain"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/websocket"
)

// openIPCSource — живая аналитика прошивки OpenIPC (Majestic).
//
// Камера отдаёт JSON по WebSocket /ws/analytics. В нём могут быть и
// прямоугольники движения, и результаты бортовой NPU-детекции:
//
//	{"src":"motion","active":true,"w":2560,"h":1440,"n":1,"total":1,
//	 "r":[[x,y,w,h,cls,score]]}
//
// Классы в поле cls заданы прошивкой: 1 — человек, 2 — машина, 3 — лицо,
// 4 — животное. Формат проверен на камере gk7205v500-sc401ai.
//
// Важно: объектная детекция заработает только после того, как на камеру
// установят NPU-модель и владелец примет EULA в её интерфейсе. До этого
// приходят только события motion, и это не ошибка нашего кода.
type openIPCSource struct {
	cam  domain.Camera
	user string
	pass string
	port int
}

func newOpenIPCSource(cam domain.Camera, user, pass string, port int) *openIPCSource {
	if port == 0 {
		port = 80
	}
	return &openIPCSource{cam: cam, user: user, pass: pass, port: port}
}

func (s *openIPCSource) Name() string { return "openipc" }

func (s *openIPCSource) Run(ctx context.Context, emit func(Event) error) error {
	ws, err := s.dial(ctx)
	if err != nil {
		return err
	}
	defer ws.Close()

	// Номера забираем отдельным опросом /api/v1/plates, а не из этого
	// потока: камера публикует по WebSocket только движение и объекты.
	// Если прошивка номеров не умеет, поллер тихо завершится.
	go s.pollPlates(ctx, emit)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Камера присылает события несколько раз в секунду. Если поток
		// замолчал совсем, соединение могло остаться открытым после
		// перезагрузки камеры — тогда переподключаемся по таймауту.
		_ = ws.SetReadDeadline(time.Now().Add(90 * time.Second))

		var raw string
		if err := websocket.Message.Receive(ws, &raw); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("поток аналитики OpenIPC прерван: %w", err)
		}

		events, err := parseOpenIPCAnalytics(raw)
		if err != nil {
			// Одно непонятное сообщение не должно рвать поток: формат
			// может дополниться в новой прошивке.
			continue
		}
		for _, ev := range events {
			// Уверенность номера по WebSocket — промежуточная: берём
			// готовую у камеры (см. enrichPlate).
			if ev.ObjectClass == "plate" {
				s.enrichPlate(ctx, &ev)
			}
			// Номер приходит текстом, без картинки. Снимаем кадр сами:
			// без него событие в журнале выглядит как «неизвестно что
			// прочитало номер». Ошибка снимка не должна терять событие —
			// текст номера ценнее картинки.
			if ev.ObjectClass == "plate" && ev.SnapshotJPEG == "" {
				if jpeg, err := s.snapshot(ctx); err != nil {
					log.Debug().Err(err).Str("camera", s.cam.Name).
						Msg("камерные события: не удалось снять кадр события номера")
				} else {
					ev.SnapshotJPEG = base64.StdEncoding.EncodeToString(jpeg)
				}
			}
			if err := emit(ev); err != nil {
				return err
			}
		}
	}
}

// Ошибка «камера не умеет читать номера»: поллер в этом случае просто
// останавливается, а не повторяет запрос каждые три секунды.
var errNoLPR = fmt.Errorf("камера не отдаёт чтения номеров")

// platesResponse — ответ /api/v1/plates прошивки OpenIPC.
//
// Формат взят из её же веб-клиента: списком последних чтений и номером
// последнего (newest). Хвост списка — это история за сессию, поэтому
// ориентируемся на seq: всё, что больше последнего виденного, — новое.
type platesResponse struct {
	Reads  []plateRead `json:"reads"`
	Newest int         `json:"newest"`
}

type plateRead struct {
	Seq         int               `json:"seq"`
	Text        string            `json:"text"`
	Conf        float64           `json:"conf"`
	Vehicle     float64           `json:"vehicle"`
	Unconfirmed bool              `json:"unconfirmed"`
	AgreedReads []plateAgreedRead `json:"agreedReads"`
	// Box — рамка номера в пикселях кадра камеры: [x, y, w, h].
	Box []float64 `json:"box"`
}

// plateAgreedRead — одно чтение из списка, которым камера сама
// подтверждает номер. Нам из него нужно только время (секунды эпохи):
// по нему ставится время события.
type plateAgreedRead struct {
	T    float64 `json:"t"`
	Conf float64 `json:"conf"`
}

// pollPlates забирает новые чтения номеров у камеры.
//
// Зачем опрос, если есть WebSocket: по /ws/analytics камера присылает
// только движение и объекты, а готовые чтения лежат в её HTTP-интерфейсе.
// Опрос раз в три секунды дешевле, чем держать ещё одно соединение, и не
// зависит от того, что прошивка решит отправить в поток.
func (s *openIPCSource) pollPlates(ctx context.Context, emit func(Event) error) {
	// Раз в две секунды: камера помнит только 32 последних чтения, и на
	// оживлённой дороге трёхсекундный опрос мог бы их провернуть. Чаще
	// незачем — after отдаёт только хвост, но каждый запрос всё равно
	// будит HTTP-сервер камеры.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	log.Debug().Str("camera", s.cam.Name).
		Msg("камерные события: опрос номеров запущен")

	lastSeq := -1
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		resp, err := s.fetchPlates(ctx, lastSeq)
		if errors.Is(err, errNoLPR) {
			log.Debug().Str("camera", s.cam.Name).
				Msg("камерные события: чтение номеров камерой не поддерживается")
			return
		}
		if err != nil {
			continue
		}

		// Первый запрос задаёт точку отсчёта: всё, что камера прочитала до
		// запуска сервера, уже история и в журнал не идёт.
		if lastSeq < 0 {
			lastSeq = resp.Newest
			// Один раз на подключение: видно, что камера умеет читать
			// номера, и не нужно включать отладку ради этого ответа.
			log.Info().Str("camera", s.cam.Name).Int("newest", resp.Newest).
				Msg("камерные события: камера отдаёт чтения номеров")
			continue
		}

		events, newLast := newPlateEvents(resp, lastSeq)
		for _, ev := range events {
			if jpeg, err := s.snapshot(ctx); err != nil {
				log.Debug().Err(err).Str("camera", s.cam.Name).
					Msg("камерные события: не удалось снять кадр события номера")
			} else {
				ev.SnapshotJPEG = base64.StdEncoding.EncodeToString(jpeg)
			}
			if err := emit(ev); err != nil {
				return
			}
		}
		lastSeq = newLast
	}
}

// enrichPlate уточняет событие номера по списку чтений камеры.
//
// Зачем. По WebSocket камера присылает чтение в процессе согласования, и
// уверенность в нём — не та, что видит оператор в её интерфейсе: в событие
// попадало «24 %» там, где камера показывала «Whole plate 99 %». Готовая
// уверенность (по всему номеру) и рамка номера лежат в /api/v1/plates —
// туда и идём за ней.
//
// Ошибка запроса событие не портит: остаётся то, что пришло по WebSocket.
func (s *openIPCSource) enrichPlate(ctx context.Context, ev *Event) {
	if ev == nil || ev.ObjectClass != "plate" {
		return
	}
	text, _ := ev.Metadata["plate_text"].(string)
	if text == "" && ev.RecognizePlate != nil {
		text = ev.RecognizePlate.Text
	}
	if text == "" {
		return
	}

	resp, err := s.fetchPlates(ctx, 0)
	if err != nil {
		return
	}
	for _, r := range resp.Reads {
		if !strings.EqualFold(normalizePlateText(r.Text), text) {
			continue
		}
		if r.Conf > 0 {
			conf := r.Conf
			if conf > 1 {
				conf /= 100
			}
			ev.Confidence = conf
			if ev.RecognizePlate != nil {
				ev.RecognizePlate.Confidence = conf
			}
		}
		if len(r.Box) >= 4 {
			ev.Metadata["plate_box"] = []float64{r.Box[0], r.Box[1], r.Box[2], r.Box[3]}
		}
		return
	}
}

// newPlateEvents превращает новые чтения камеры в события.
//
// lastSeq — номер последнего уже обработанного чтения. Возвращаем и
// новый lastSeq: камера нумерует чтения подряд, и по этой нумерации
// проще отличить новое от истории, чем по времени (часы камеры и
// сервера расходятся).
//
// Неподтверждённые чтения (unconfirmed) отбрасываем: камера ещё
// согласовывает номер, и на одну машину иначе пришло бы несколько разных
// вариантов. Пустой текст после приведения — тоже: такое чтение ничего
// не сообщает.
func newPlateEvents(resp *platesResponse, lastSeq int) ([]Event, int) {
	var out []Event
	newLast := lastSeq
	for _, r := range resp.Reads {
		// Счётчик двигаем даже по отброшенным чтениям: иначе пустое или
		// неподтверждённое чтение держало бы lastSeq на месте, и следующее
		// новое считалось бы новым повторно.
		if r.Seq > newLast {
			newLast = r.Seq
		}
		if r.Seq <= lastSeq || r.Unconfirmed {
			continue
		}
		text := normalizePlateText(r.Text)
		if text == "" {
			continue
		}

		conf := r.Conf
		if conf <= 0 {
			conf = 0.8
		}
		if conf > 1 {
			conf /= 100
		}

		// Время чтения камера отдаёт сама (t последнего согласованного
		// чтения), но ему верим только после проверки: однажды оттуда
		// пришло значение, дающее 2223 год (см. cameraTimeOrNow).
		now := time.Now()
		var agreed float64
		if n := len(r.AgreedReads); n > 0 {
			agreed = r.AgreedReads[n-1].T
		}
		at := now
		if agreed > 0 {
			at = cameraTimeOrNow(time.Unix(int64(agreed), 0), now)
		}

		out = append(out, Event{
			Timestamp:   eventTime(at),
			ObjectClass: "plate",
			Confidence:  conf,
			Metadata: map[string]any{
				"analytics_src": "plate",
				"native":        true,
				"plate_text":    text,
				"camera_read":   true,
				"read_seq":      r.Seq,
			},
			RecognizePlate: &PlateProbe{Text: text, Confidence: conf},
		})
	}

	if resp.Newest > newLast {
		newLast = resp.Newest
	}
	return out, newLast
}

// fetchPlates читает последние распознанные номера у камеры.
//
// Параметр after — просьба к камере отдать только чтения новее указанного
// номера: у неё в памяти всего 32 последних, и на оживлённой дороге список
// успевает провернуться, если опрашивать редко. С after камера отвечает
// коротким хвостом, и опрос можно делать чаще без лишнего трафика.
func (s *openIPCSource) fetchPlates(ctx context.Context, after int) (*platesResponse, error) {
	// after=0 — «отдай все последние»: так выглядит первый опрос, когда
	// точка отсчёта ещё не известна.
	if after < 0 {
		after = 0
	}
	addr := cameraHTTPDialAddr(s.cam, s.port)
	if addr == "" {
		return nil, fmt.Errorf("не задан IP-адрес камеры")
	}
	url := fmt.Sprintf("http://%s/api/v1/plates?after=%d", addr, after)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if s.user != "" {
		req.SetBasicAuth(s.user, s.pass)
	}

	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNoLPR
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("камера вернула %d на запрос номеров", resp.StatusCode)
	}

	var out platesResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// snapshot снимает кадр с камеры для события.
//
// Используется тот же HTTP-интерфейс, что и для превью: /image.jpg отдаёт
// текущий кадр основного потока. Ограничение по размеру — защита от
// неожиданно огромного ответа: кадр 4K в JPEG весит около 400 КБ.
func (s *openIPCSource) snapshot(ctx context.Context) ([]byte, error) {
	addr := cameraHTTPDialAddr(s.cam, s.port)
	if addr == "" {
		return nil, fmt.Errorf("не задан IP-адрес камеры")
	}
	url := fmt.Sprintf("http://%s/image.jpg", addr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if s.user != "" {
		req.SetBasicAuth(s.user, s.pass)
	}

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("камера вернула %d на запрос кадра", resp.StatusCode)
	}

	const maxSnapshot = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshot))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("камера вернула пустой кадр")
	}
	return data, nil
}

// dial открывает WebSocket с Basic-авторизацией.
//
// net.Dialer, а не websocket.DialConfig: только так можно прервать
// подключение по контексту и задать таймаут. Камера, выключенная в
// сети, иначе держала бы горутину до системного таймаута.
func (s *openIPCSource) dial(ctx context.Context) (*websocket.Conn, error) {
	addr := cameraHTTPDialAddr(s.cam, s.port)
	if addr == "" {
		return nil, fmt.Errorf("не задан IP-адрес камеры")
	}
	dialer := &net.Dialer{Timeout: 6 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("не удалось подключиться к аналитике камеры: %w", err)
	}

	config, err := websocket.NewConfig(
		fmt.Sprintf("ws://%s/ws/analytics", addr),
		fmt.Sprintf("http://%s/", addr),
	)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if s.user != "" {
		config.Header.Set("Authorization",
			"Basic "+base64.StdEncoding.EncodeToString([]byte(s.user+":"+s.pass)))
	}

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	ws, err := websocket.NewClient(config, conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("камера отклонила подключение к аналитике: %w", err)
	}
	_ = ws.SetDeadline(time.Time{})
	return ws, nil
}

// openIPCAnalytics — сообщение /ws/analytics.
type openIPCAnalytics struct {
	Src    string      `json:"src"`
	Active bool        `json:"active"`
	W      int         `json:"w"`
	H      int         `json:"h"`
	N      int         `json:"n"`
	Total  int         `json:"total"`
	R      [][]float64 `json:"r"`

	// Поля ветки номеров (src=plate). Камера с прошивкой Ultimate читает
	// номер на своём NPU и присылает уже готовый текст.
	Text        string `json:"text"`
	Read        int    `json:"read"`
	Chars       []int  `json:"chars"`
	Unconfirmed bool   `json:"unconfirmed"`
}

// parseOpenIPCAnalytics переводит сообщение камеры в события.
func parseOpenIPCAnalytics(raw string) ([]Event, error) {
	var msg openIPCAnalytics
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		return nil, err
	}
	if !msg.Active {
		// active=false — движение закончилось. Публиковать его как
		// обнаружение нельзя: тревога пришла бы после события.
		return nil, nil
	}

	src := strings.ToLower(strings.TrimSpace(msg.Src))
	if strings.Contains(src, "plate") {
		return parseOpenIPCPlate(msg)
	}

	meta := map[string]any{
		"analytics_src": msg.Src,
		"native":        true,
	}
	if msg.Total > 0 {
		meta["total"] = msg.Total
	}

	// Ветка движения. Прямоугольники движения приходят без класса —
	// это не объекты, и выдавать их за людей нельзя. Но если в сообщении
	// с src=motion уже есть классы (новая прошивка объединила источники),
	// идём в объектную ветку, а не теряем людей и машины.
	if (src == "" || strings.Contains(src, "motion")) && !hasObjectClass(msg.R) {
		return []Event{{
			Timestamp:   eventTime(time.Now()),
			ObjectClass: "motion",
			Confidence:  0.5,
			Metadata:    meta,
		}}, nil
	}

	var events []Event
	for _, r := range msg.R {
		if len(r) < 4 {
			continue
		}
		class, conf, ok := openIPCClass(r)
		if !ok {
			continue
		}

		ev := Event{
			Timestamp:   eventTime(time.Now()),
			ObjectClass: class,
			Confidence:  conf,
			Metadata:    cloneMeta(meta),
		}
		if msg.W > 0 && msg.H > 0 {
			ev.BBox = map[string]float64{
				"x": r[0] / float64(msg.W),
				"y": r[1] / float64(msg.H),
				"w": r[2] / float64(msg.W),
				"h": r[3] / float64(msg.H),
			}
		}
		events = append(events, ev)
	}

	// Камера иногда сообщает класс без прямоугольника — например,
	// «человек в кадре» от простого детектора. Тогда событие всё равно
	// полезно, но без рамки.
	if len(events) == 0 {
		if class := classFromSource(src); class != "" {
			events = append(events, Event{
				Timestamp:   eventTime(time.Now()),
				ObjectClass: class,
				Confidence:  0.6,
				Metadata:    meta,
			})
		}
	}
	return events, nil
}

// parseOpenIPCPlate переводит сообщение камеры о прочитанном номере.
//
// Камера присылает {"src":"plate","active":true,"text":"А123ВС77",
// "read":17,"chars":[...],"r":[[x,y,w,h,cls,score]],"unconfirmed":false}.
// Текст уже проверен её собственным согласованием (для этого в её
// настройках есть confirmReads), поэтому серверу остаётся записать
// событие — своего OCR здесь не нужно.
//
// unconfirmed=true означает предварительное чтение, которое камера ещё
// не подтвердила. Такие события отбрасываем: иначе на одну машину
// приходило бы несколько записей с разными вариантами номера.
func parseOpenIPCPlate(msg openIPCAnalytics) ([]Event, error) {
	if !msg.Active {
		return nil, nil
	}
	text := normalizePlateText(msg.Text)
	if text == "" || msg.Unconfirmed {
		return nil, nil
	}

	meta := map[string]any{
		"analytics_src": "plate",
		"native":        true,
		"plate_text":    text,
		"camera_read":   true,
	}
	if msg.Read > 0 {
		meta["read_seq"] = msg.Read
	}
	if len(msg.Chars) > 0 {
		meta["plate_chars"] = len(msg.Chars)
	}

	conf := 0.8
	var bbox map[string]float64
	if len(msg.R) > 0 && len(msg.R[0]) >= 4 {
		r := msg.R[0]
		// Уверенность — последний элемент рамки: набор полей у прошивок
		// отличается (шесть или семь), а счёт идёт всегда в конце.
		if len(r) >= 6 && r[len(r)-1] > 0 {
			conf = r[len(r)-1]
			if conf > 1 {
				conf /= 100
			}
		}
		if msg.W > 0 && msg.H > 0 {
			bbox = map[string]float64{
				"x": r[0] / float64(msg.W),
				"y": r[1] / float64(msg.H),
				"w": r[2] / float64(msg.W),
				"h": r[3] / float64(msg.H),
			}
		}
	}

	return []Event{{
		Timestamp:   eventTime(time.Now()),
		ObjectClass: "plate",
		Confidence:  conf,
		BBox:        bbox,
		Metadata:    meta,
		RecognizePlate: &PlateProbe{
			Text:       text,
			Confidence: conf,
		},
	}}, nil
}

// normalizePlateText приводит номер к виду, в котором его хранит журнал:
// верхний регистр, без пробелов и дефисов. Камера может прислать
// «А 123 ВС 77», и без приведения один и тот же номер искался бы двумя
// способами.
func normalizePlateText(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch {
		case r >= 'А' && r <= 'Я', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hasObjectClass сообщает, есть ли в сообщении распознанный класс.
func hasObjectClass(boxes [][]float64) bool {
	for _, r := range boxes {
		if len(r) < 5 {
			continue
		}
		if _, _, ok := openIPCClass(r); ok {
			return true
		}
	}
	return false
}

// openIPCClass разбирает элемент r: [x,y,w,h,cls,score].
func openIPCClass(r []float64) (string, float64, bool) {
	key := r[4]
	class := ""
	switch int(key) {
	case 1:
		class = "person"
	case 2:
		class = "car"
	case 3:
		// Лицо — не отдельный класс объектов в нашем журнале. Основное
		// событие — человек; подтип остаётся в metadata.
		class = "person"
	case 4:
		class = "dog"
	default:
		return "", 0, false
	}

	conf := 0.6
	if len(r) >= 6 && r[5] > 0 {
		conf = r[5]
		if conf > 1 {
			conf /= 100
		}
	}
	return class, conf, true
}

func classFromSource(src string) string {
	switch {
	case strings.Contains(src, "human"), strings.Contains(src, "person"), strings.Contains(src, "people"):
		return "person"
	case strings.Contains(src, "vehicle"), strings.Contains(src, "car"), strings.Contains(src, "truck"):
		return "car"
	case strings.Contains(src, "animal"), strings.Contains(src, "dog"), strings.Contains(src, "cat"):
		return "dog"
	}
	return ""
}

func cloneMeta(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src)+1)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
