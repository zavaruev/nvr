package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Алиасы комнат шлюза живут в go2rtc рядом с потоками камер. Монитор
// удалял их как «сиротские» каждые 15 секунд, потому что они не камеры
// из базы, — и после рестарта go2rtc весь дом оставался без звука.
// NVR_EXTRA_STREAMS — список имён, которые монитор не трогает.
func TestExtraStreamsAreNeverPruned(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = append(deleted, r.URL.Query().Get("src"))
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()

	t.Setenv("NVR_EXTRA_STREAMS", "livingroom,entrance2")
	m := NewCameraStatusMonitor(nil, srv.URL)
	m.client = srv.Client()

	paths := map[string]bool{
		"livingroom":        true,
		"entrance2":         true,
		"some-orphan":       true,
		"11111111-1111-1111-1111-111111111111": true,
	}
	expected := map[string]bool{
		"11111111-1111-1111-1111-111111111111": true,
	}
	m.pruneOrphanPaths(context.Background(), paths, expected)

	for _, name := range deleted {
		if name == "livingroom" || name == "entrance2" {
			t.Fatalf("a configured extra stream was pruned: %s", name)
		}
	}
	if !strings.Contains(strings.Join(deleted, ","), "some-orphan") {
		t.Fatalf("a real orphan must still be pruned: %v", deleted)
	}
}
