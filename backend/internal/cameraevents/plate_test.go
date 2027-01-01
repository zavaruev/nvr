package cameraevents

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nvr/backend/internal/domain"
)

// Чтение номера камерой: камера присылает готовый текст, серверу остаётся
// записать событие. Формат взят из её веб-клиента (mj-plates.js): поля
// src=plate, text, read, chars, unconfirmed.
func TestParseOpenIPCPlate(t *testing.T) {
	raw := `{"src":"plate","active":true,"text":"А123ВС77","read":17,"chars":[1,2,3],"w":3840,"h":2160,"r":[[100,50,200,60,0,0.93]],"unconfirmed":false}`
	events, err := parseOpenIPCAnalytics(raw)
	if err != nil {
		t.Fatalf("разбор: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("ожидалось одно событие, получено %d", len(events))
	}

	ev := events[0]
	if ev.ObjectClass != "plate" {
		t.Errorf("класс = %q, ожидался plate", ev.ObjectClass)
	}
	if ev.RecognizePlate == nil || ev.RecognizePlate.Text != "А123ВС77" {
		t.Fatalf("номер не разобран: %+v", ev.RecognizePlate)
	}
	if ev.Metadata["plate_text"] != "А123ВС77" {
		t.Errorf("plate_text = %v", ev.Metadata["plate_text"])
	}
	if ev.Metadata["camera_read"] != true {
		t.Errorf("camera_read = %v", ev.Metadata["camera_read"])
	}
	if ev.Metadata["read_seq"] != 17 {
		t.Errorf("read_seq = %v", ev.Metadata["read_seq"])
	}
	// Уверенность берётся из рамки (r[0][6]).
	if ev.Confidence < 0.9 || ev.Confidence > 0.95 {
		t.Errorf("confidence = %v", ev.Confidence)
	}
	// Рамка переводится в доли кадра.
	if ev.BBox == nil || ev.BBox["w"] < 0.05 || ev.BBox["w"] > 0.06 {
		t.Errorf("bbox = %+v", ev.BBox)
	}
}

// Предварительное чтение не публикуем: камера ещё не согласовала номер,
// и на одну машину пришло бы несколько разных вариантов.
func TestParseOpenIPCPlateSkipsUnconfirmed(t *testing.T) {
	events, err := parseOpenIPCAnalytics(`{"src":"plate","active":true,"text":"А123ВС77","unconfirmed":true}`)
	if err != nil {
		t.Fatalf("разбор: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("неподтверждённое чтение попало в события: %+v", events)
	}
}

// Камера может прислать номер с пробелами и в нижнем регистре: в журнале
// он должен совпадать с тем, что ищут и с чем сравнивают справочник.
func TestNormalizePlateText(t *testing.T) {
	cases := map[string]string{
		"а 123 вс 77": "А123ВС77",
		" A123BC77 ":  "A123BC77",
		"О001ОО99":    "О001ОО99",
		"AB-123-CD":   "AB123CD",
		"":            "",
		"   ":         "",
	}
	for in, want := range cases {
		if got := normalizePlateText(in); got != want {
			t.Errorf("normalizePlateText(%q) = %q, ожидалось %q", in, got, want)
		}
	}
}

// Опрос /api/v1/plates: новыми считаются только чтения после lastSeq,
// неподтверждённые и пустые отбрасываются.
func TestNewPlateEvents(t *testing.T) {
	resp := &platesResponse{
		Newest: 12,
		Reads: []plateRead{
			{Seq: 10, Text: "А001АА77"},                    // уже обработано
			{Seq: 11, Text: "в 002 вв 77", Conf: 0.91},     // новое, привести к верхнему регистру
			{Seq: 12, Text: "С003СС77", Unconfirmed: true}, // предварительное
			{Seq: 13, Text: "   "},                         // пустое
		},
	}
	events, last := newPlateEvents(resp, 10)
	if last != 13 {
		t.Errorf("lastSeq = %d, ожидалось 13 (максимум из newest и seq)", last)
	}
	if len(events) != 1 {
		t.Fatalf("ожидалось одно событие, получено %d", len(events))
	}
	ev := events[0]
	if ev.RecognizePlate == nil || ev.RecognizePlate.Text != "В002ВВ77" {
		t.Errorf("номер = %+v", ev.RecognizePlate)
	}
	if ev.Confidence < 0.9 || ev.Confidence > 0.92 {
		t.Errorf("уверенность = %v", ev.Confidence)
	}
	if ev.Metadata["read_seq"] != 11 {
		t.Errorf("read_seq = %v", ev.Metadata["read_seq"])
	}
}

// Время чтения приходит от камеры, но однажды в нём оказалось значение,
// дающее 27.03.2223 (16.12.2026, «на гараже»). Такое событие уезжает в
// конец журнала и шкалы архива. Время камеры берём, только если оно
// правдоподобно; иначе ставим момент приёма.
func TestNewPlateEventsCameraTime(t *testing.T) {
	at := time.Now().Add(-2 * time.Minute).Truncate(time.Second)

	good := []plateRead{{Seq: 1, Text: "А001АА77", AgreedReads: []plateAgreedRead{{T: float64(at.Unix())}}}}
	events, _ := newPlateEvents(&platesResponse{Newest: 1, Reads: good}, 0)
	if len(events) != 1 {
		t.Fatalf("ожидалось одно событие, получено %d", len(events))
	}
	if got := time.Unix(int64(events[0].Timestamp), 0); !got.Equal(at) {
		t.Errorf("время события = %v, ожидалось время камеры %v", got, at)
	}

	// То самое значение со стенда: 7991277596 секунд эпохи.
	bad := []plateRead{{Seq: 2, Text: "Е267УМ147", AgreedReads: []plateAgreedRead{{T: 7991277596}}}}
	events, _ = newPlateEvents(&platesResponse{Newest: 2, Reads: bad}, 1)
	if len(events) != 1 {
		t.Fatalf("ожидалось одно событие, получено %d", len(events))
	}
	ts := time.Unix(int64(events[0].Timestamp), 0)
	if d := time.Since(ts); d > time.Minute || d < -time.Minute {
		t.Errorf("неправдоподобное время камеры попало в событие: %v", ts)
	}
}

// Первый опрос задаёт точку отсчёта: история камеры в журнал не идёт.
func TestNewPlateEventsBaseline(t *testing.T) {
	resp := &platesResponse{Newest: 7, Reads: []plateRead{{Seq: 7, Text: "Е777ЕЕ77"}}}
	events, last := newPlateEvents(resp, 7)
	if len(events) != 0 {
		t.Errorf("старое чтение попало в события: %+v", events)
	}
	if last != 7 {
		t.Errorf("lastSeq = %d", last)
	}
}

// Уверенность номера по WebSocket — промежуточная (в событие попадало 24 %
// там, где камера показывает «Whole plate 99 %»). Готовую уверенность и
// рамку номера отдаёт /api/v1/plates — оттуда её и берём.
func TestEnrichPlateConfidence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/plates" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"reads":[{"seq":3,"text":"E217HY147","conf":99,`+
			`"vehicle":24,"box":[1532,86,687,428]}],"newest":3}`)
	}))
	defer srv.Close()

	host, portText, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("адрес сервера: %v", err)
	}
	port, _ := strconv.Atoi(portText)
	src := &openIPCSource{cam: domain.Camera{Name: "на гараже", IP: host}, port: port}

	ev := Event{
		ObjectClass:    "plate",
		Confidence:     0.24,
		Metadata:       map[string]any{"plate_text": "E217HY147"},
		RecognizePlate: &PlateProbe{Text: "E217HY147", Confidence: 0.24},
	}
	src.enrichPlate(context.Background(), &ev)

	if ev.Confidence < 0.98 {
		t.Fatalf("уверенность = %v, ожидалось 0.99", ev.Confidence)
	}
	if ev.RecognizePlate == nil || ev.RecognizePlate.Confidence < 0.98 {
		t.Fatalf("уверенность пробы не обновлена: %+v", ev.RecognizePlate)
	}
	if box, ok := ev.Metadata["plate_box"].([]float64); !ok || len(box) != 4 {
		t.Fatalf("рамка номера не сохранена: %v", ev.Metadata["plate_box"])
	}

	// Событие другого номера не должно получить чужую уверенность.
	other := Event{ObjectClass: "plate", Confidence: 0.24,
		Metadata: map[string]any{"plate_text": "А000АА77"}}
	src.enrichPlate(context.Background(), &other)
	if other.Confidence != 0.24 {
		t.Fatalf("чужой номер изменил уверенность: %v", other.Confidence)
	}
}
