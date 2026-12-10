package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Имя комнаты в go2rtc должно быть АЛИАСОМ внутреннего потока NVR, а не
// адресом камеры: прямой адрес добавил бы вторую RTSP-сессию к камере, а у
// неё ограниченный бюджет подключений.
//
// Заглушка ведёт себя как go2rtc: PUT регистрирует источник, GET его отдаёт.
// После регистрации сервис перечитывает поток и проверяет, что он реально
// создан, поэтому статичная заглушка проверяла бы не то поведение.
func TestEnsureRoomAliasRegistersAnAliasOfTheInternalStream(t *testing.T) {
	var putQuery string
	registered := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"producers":[` + registered + `]}`))
			return
		}
		putQuery = r.URL.RawQuery
		q, _ := url.ParseQuery(putQuery)
		registered = `{"url":"` + q.Get("src") + `"}`
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GO2RTC_RTSP_BASE", "rtsp://127.0.0.1:18554")

	svc := NewCameraService(nil, srv.URL)
	camID := uuid.MustParse("e21e0a29-be66-4f2b-b245-e6383bbec74d")
	if err := svc.EnsureRoomAlias(context.Background(), "livingroom", camID); err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(putQuery)
	if err != nil {
		t.Fatal(err)
	}
	// Параметры в строке запроса: в теле go2rtc отвечает 200 и ничего не создаёт.
	if q.Get("name") != "livingroom" {
		t.Fatalf("name = %q, want livingroom", q.Get("name"))
	}
	if want := "rtsp://127.0.0.1:18554/" + camID.String(); q.Get("src") != want {
		t.Fatalf("src = %q, want %q", q.Get("src"), want)
	}
}

// Отказ go2rtc должен быть ошибкой: иначе оператор включит комнату, которая
// против несуществующего потока никогда не заговорит.
func TestEnsureRoomAliasReportsGo2rtcRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	svc := NewCameraService(nil, srv.URL)
	if err := svc.EnsureRoomAlias(context.Background(), "livingroom", uuid.New()); err == nil {
		t.Fatal("a rejected registration must return an error")
	}
}

// Уже правильный алиас не перезаписывается: PUT по живому потоку заставляет
// go2rtc пересоздавать producer, а это операция, из-за которой камера
// однажды забила очередь отправки.
func TestEnsureRoomAliasLeavesAMatchingAliasAlone(t *testing.T) {
	camID := uuid.MustParse("e21e0a29-be66-4f2b-b245-e6383bbec74d")
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"producers":[{"url":"rtsp://127.0.0.1:18554/` + camID.String() + `"}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GO2RTC_RTSP_BASE", "rtsp://127.0.0.1:18554")

	svc := NewCameraService(nil, srv.URL)
	if err := svc.EnsureRoomAlias(context.Background(), "livingroom", camID); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "GET /api/streams" {
		t.Fatalf("expected only the read, got %v", calls)
	}
}

// Другой источник перезаписывается: оператор мог сменить камеру комнаты.
func TestEnsureRoomAliasReplacesADifferentAlias(t *testing.T) {
	current := "rtsp://127.0.0.1:18554/someone-else"
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"producers":[{"url":"` + current + `"}]}`))
			return
		}
		// PUT регистрирует новый источник, как настоящий go2rtc.
		q, _ := url.ParseQuery(r.URL.RawQuery)
		current = q.Get("src")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GO2RTC_RTSP_BASE", "rtsp://127.0.0.1:18554")

	svc := NewCameraService(nil, srv.URL)
	if err := svc.EnsureRoomAlias(context.Background(), "livingroom", uuid.New()); err != nil {
		t.Fatal(err)
	}
	// GET (узнать текущий) -> PUT (заменить) -> GET (убедиться, что заменилось).
	if joined := strings.Join(calls, ","); joined != "GET,PUT,GET" {
		t.Fatalf("a different source must be replaced and verified, got %v", calls)
	}
}
