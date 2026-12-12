package handlers

import (
	"net/http/httptest"
	"testing"

	"github.com/nvr/backend/internal/domain"
)

// TestIceTurnHost проверяет, какой адрес релея сервер сообщает клиенту.
//
// Случай «клиент из своей сети» здесь главный. Проверено на живом стенде
// 11.12.2026: телефон в домашней сети получал имя домена, роутер резолвил его
// в собственный адрес, релей не отвечал, сбор ICE не завершался — и звонок не
// отправлялся вовсе. Тест держит это поведение зафиксированным, чтобы возврат
// к домену для локальных клиентов не прошёл незамеченным.
func TestIceTurnHost(t *testing.T) {
	settings := &domain.SipSettings{TurnServer: "nvr.example.org"}

	cases := []struct {
		name    string
		lanHost string
		local   bool
		want    string
	}{
		{name: "клиент из своей сети — локальный адрес", lanHost: "192.168.1.10", local: true, want: "192.168.1.10"},
		{name: "клиент снаружи — домен", lanHost: "192.168.1.10", local: false, want: "nvr.example.org"},
		{name: "свой адрес неизвестен — домен", lanHost: "", local: true, want: "nvr.example.org"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := iceTurnHost(settings, c.lanHost, c.local); got != c.want {
				t.Fatalf("получили %q, ожидали %q", got, c.want)
			}
		})
	}
}

// TestBuildIceServers проверяет состав списка ICE для локального и внешнего
// клиента: путь TLS с локальным адресом не предлагается, потому что
// сертификат выписан на домен.
func TestBuildIceServers(t *testing.T) {
	settings := &domain.SipSettings{
		TurnServer:   "nvr.example.org",
		TurnPort:     3478,
		TurnTLSPort:  5349,
		TurnUsername: "nvr",
		TurnPassword: "secret",
	}

	local := buildIceServers(settings, "192.168.1.10", true)
	if len(local) != 1 {
		t.Fatalf("ожидался один ICE-сервер, получили %d", len(local))
	}
	for _, u := range local[0]["urls"].([]string) {
		if u == "turns:192.168.1.10:5349?transport=tcp" {
			t.Fatalf("локальному клиенту предложен TLS по адресу: %s", u)
		}
	}

	external := buildIceServers(settings, "nvr.example.org", true)
	urls := external[0]["urls"].([]string)
	found := false
	for _, u := range urls {
		if u == "turns:nvr.example.org:5349?transport=tcp" {
			found = true
		}
	}
	if !found {
		t.Fatalf("внешнему клиенту не предложен TLS-путь: %v", urls)
	}

	// Без закрытого ключа TLS-слушатель у релея не поднимается. Путь turns:
	// в этом случае предлагать нельзя: клиент потратит на него время и
	// отложит отправку звонка (проверено на живом стенде).
	noTLS := buildIceServers(settings, "nvr.example.org", false)
	for _, u := range noTLS[0]["urls"].([]string) {
		if u[:6] == "turns:" {
			t.Fatalf("предложен TLS-путь без ключа: %s", u)
		}
	}
}

// TestClientInLocalNet проверяет определение «свой или чужой» по адресу
// клиента и полю «Свои сети».
func TestClientInLocalNet(t *testing.T) {
	settings := &domain.SipSettings{LocalNet: "192.168.1.0/24, 10.0.0.0/8"}

	in := httptest.NewRequest("GET", "/api/v1/sip/my-line", nil)
	in.RemoteAddr = "192.168.1.55:51234"
	if !clientInLocalNet(in, settings) {
		t.Fatal("адрес 192.168.1.55 должен считаться своим")
	}

	out := httptest.NewRequest("GET", "/api/v1/sip/my-line", nil)
	out.RemoteAddr = "203.0.113.7:51234"
	if clientInLocalNet(out, settings) {
		t.Fatal("внешний адрес не должен считаться своим")
	}
}
