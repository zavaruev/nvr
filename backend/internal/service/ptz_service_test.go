package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPTZSoap11Fallback проверяет, что клиент переключается на SOAP 1.1,
// если камера отвергает 1.2.
//
// Именно так ведёт себя Vivotek SD9364-EHL: на SOAP 1.2 отвечает
// ter:Namespace. Без отката PTZ с этой камерой не работает вообще.
func TestPTZSoap11Fallback(t *testing.T) {
	var used11 int
	var lastBody string
	var lastSoapAction string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody = string(body)

		// Камера понимает только SOAP 1.1: на 1.2 отвечаем ошибкой
		// пространства имён, как настоящее устройство.
		if strings.Contains(r.Header.Get("Content-Type"), "application/soap+xml") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error">
 <env:Body><env:Fault><env:Code><env:Value>env:Sender</env:Value>
 <env:Subcode><env:Value>ter:Namespace</env:Value></env:Subcode></env:Code>
 <env:Reason><env:Text>Namespace Error</env:Text></env:Reason></env:Fault></env:Body>
</env:Envelope>`))
			return
		}

		used11++
		lastSoapAction = r.Header.Get("SOAPAction")

		switch {
		case strings.Contains(lastBody, "GetProfiles"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope" xmlns:tt="http://www.onvif.org/ver10/schema">
 <env:Body><GetProfilesResponse><Profiles token="Profile1"/></GetProfilesResponse></env:Body>
</env:Envelope>`))
		case strings.Contains(lastBody, "GetConfigurations"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope">
 <env:Body><GetConfigurationsResponse><PTZConfiguration token="ptzconfiguration_i0"/></GetConfigurationsResponse></env:Body>
</env:Envelope>`))
		case strings.Contains(lastBody, "GetStatus"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
 <env:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position>
  <tt:PanTilt x="-0.27550" y="-0.37560"/><tt:Zoom x="0.14819"/>
 </tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></env:Body>
</env:Envelope>`))
		case strings.Contains(lastBody, "RelativeMove"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope"><env:Body><RelativeMoveResponse/></env:Body></env:Envelope>`))
		default:
			_, _ = w.Write([]byte(`<?xml version="1.0"?><env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope"><env:Body/></env:Envelope>`))
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	client := NewPTZServiceClient()

	st, err := client.GetStatus(context.Background(), addr, "user", "pass")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if !st.Supports {
		t.Fatal("камера должна считаться поддерживающей PTZ")
	}
	if st.Pan != -0.2755 || st.Tilt != -0.3756 {
		t.Fatalf("положение разобрано неверно: %+v", st)
	}
	if used11 == 0 {
		t.Fatal("клиент не переключился на SOAP 1.1")
	}

	// Версия запоминается: следующая команда должна идти сразу по 1.1.
	used11 = 0
	if err := client.RelativeMove(context.Background(), addr, "user", "pass", 12.5, -3, 0.4); err != nil {
		t.Fatalf("RelativeMove: %v", err)
	}
	if used11 != 1 {
		t.Fatalf("RelativeMove ушёл не по SOAP 1.1 (запросов: %d)", used11)
	}
	if !strings.Contains(lastBody, "RelativeMove") ||
		!strings.Contains(lastBody, "SphericalTranslationSpaceDegrees") {
		t.Fatalf("тело RelativeMove собрано неверно: %s", lastBody)
	}
	if !strings.Contains(lastSoapAction, "RelativeMove") {
		t.Fatalf("SOAPAction не задан: %q", lastSoapAction)
	}
}

// TestPTZSetPresetToken проверяет разбор токена из ответа SetPreset.
func TestPTZSetPresetToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.Header.Get("Content-Type"), "application/soap+xml"):
			// Камера принимает только 1.1.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope" xmlns:ter="http://www.onvif.org/ver10/error"><env:Body><env:Fault><env:Reason><env:Text>Namespace Error</env:Text></env:Reason><env:Subcode><env:Value>ter:Namespace</env:Value></env:Subcode></env:Fault></env:Body></env:Envelope>`))
		case strings.Contains(string(body), "GetProfiles"):
			_, _ = w.Write([]byte(`<x><Profiles token="Profile1"/></x>`))
		case strings.Contains(string(body), "GetConfigurations"):
			_, _ = w.Write([]byte(`<x><PTZConfiguration token="ptzconfiguration_i0"/></x>`))
		case strings.Contains(string(body), "SetPreset"):
			_, _ = w.Write([]byte(`<x><SetPresetResponse><PresetToken>7</PresetToken></SetPresetResponse></x>`))
		default:
			_, _ = w.Write([]byte(`<x/>`))
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	client := NewPTZServiceClient()

	token, err := client.SetPreset(context.Background(), addr, "user", "pass", "Дом & калитка")
	if err != nil {
		t.Fatalf("SetPreset: %v", err)
	}
	if token != "7" {
		t.Fatalf("token = %q, want 7", token)
	}
}

// TestCandidatePorts — ONVIF ищется на типовых портах, а после первого
// удачного ответа перебор прекращается: у V380 (macro-video) служба на
// 8899, и без этого PTZ-управление молчало, считая камеру неповоротливой.
func TestCandidatePorts(t *testing.T) {
	c := NewPTZServiceClient()
	ports := c.candidatePorts("192.168.1.181")
	if len(ports) != 4 || ports[0] != 0 {
		t.Fatalf("ожидались типовые порты (80 без порта, 8899, 8000, 8080), получено %v", ports)
	}
	c.rememberPort("192.168.1.181", 8899)
	if got := c.candidatePorts("192.168.1.181"); len(got) != 1 || got[0] != 8899 {
		t.Fatalf("после запоминания должен остаться один порт, получено %v", got)
	}
}
