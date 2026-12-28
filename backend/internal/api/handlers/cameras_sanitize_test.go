package handlers

import (
	"testing"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/service"
)

func TestSanitizeCameraMasksStreamsEvenWithoutSettings(t *testing.T) {
	cam := domain.Camera{
		Name:       "Cam1",
		RTSPUrl:    "rtsp://ipeye:Secret123@cam.example.com:11554/live/main",
		MainStream: "rtsp://cam.example.com:13554/user=admin&password=Secret!&channel=1&stream=0.sdp?",
		SubStream:  "rtsp://ipeye:Secret%21@cam.example.com:12554/stream=1",
		Settings:   nil,
	}

	sanitizeCamera(&cam)

	if cam.RTSPUrl != "rtsp://ipeye:*****@cam.example.com:11554/live/main" {
		t.Fatalf("RTSPUrl not masked: %q", cam.RTSPUrl)
	}
	if cam.MainStream != "rtsp://cam.example.com:13554/user=admin&password=*****&channel=1&stream=0.sdp?" {
		t.Fatalf("MainStream not masked: %q", cam.MainStream)
	}
	if cam.SubStream != "rtsp://ipeye:*****@cam.example.com:12554/stream=1" {
		t.Fatalf("SubStream not masked: %q", cam.SubStream)
	}
}

func TestSanitizeCameraSetsHasPasswordAndStripsCredentials(t *testing.T) {
	cam := domain.Camera{
		Name:       "Cam2",
		MainStream: "rtsp://192.168.1.10/stream=0",
		Settings: map[string]any{
			"username": "root",
			"password": "mySecretPassword",
			"vendor":   "openipc",
		},
	}

	sanitizeCamera(&cam)

	if _, exists := cam.Settings["username"]; exists {
		t.Fatalf("expected username to be deleted from settings")
	}
	if _, exists := cam.Settings["password"]; exists {
		t.Fatalf("expected password to be deleted from settings")
	}
	if hasPwd, _ := cam.Settings["has_password"].(bool); !hasPwd {
		t.Fatalf("expected has_password=true in settings, got %v", cam.Settings["has_password"])
	}
	if cam.Settings["vendor"] != "openipc" {
		t.Fatalf("expected non-secret vendor setting preserved, got %v", cam.Settings["vendor"])
	}
}

func TestSanitizeCameraSetsHasMcpTokenAndStripsIt(t *testing.T) {
	cam := domain.Camera{
		Name:       "Cam3",
		MainStream: "rtsp://192.168.1.10/stream=0",
		Settings: map[string]any{
			"password":  "mySecretPassword",
			"mcp_token": "mjmcp_abcdef",
		},
	}

	sanitizeCamera(&cam)

	if _, exists := cam.Settings[domain.CameraMCPKey]; exists {
		t.Fatalf("expected mcp_token to be deleted from settings")
	}
	if has, _ := cam.Settings["has_mcp_token"].(bool); !has {
		t.Fatalf("expected has_mcp_token=true in settings, got %v", cam.Settings["has_mcp_token"])
	}
}

func TestResolveProbeCredentials(t *testing.T) {
	cam := &domain.Camera{
		MainStream: "rtsp://ipeye:MainPass@cam.example.com:11554/live/main",
		SubStream:  "rtsp://ipeye:SubPass@cam.example.com:11554/live/sub",
		Settings: map[string]any{
			"username": "admin",
			"password": "SettingsPass",
		},
	}

	// Проверка замаскированного sub_stream должна подставить SubPass.
	url, user, pass := resolveProbeCredentials(
		cam,
		service.MaskRTSPURL(cam.SubStream),
		"",
		"",
	)
	if url != cam.SubStream {
		t.Fatalf("resolved sub URL = %q, want %q", url, cam.SubStream)
	}
	if user != "admin" || pass != "SettingsPass" {
		t.Fatalf("resolved creds = (%q, %q), want (admin, SettingsPass)", user, pass)
	}

	// Проверка изменённого пути с маской должна восстановить MainPass.
	url2, _, _ := resolveProbeCredentials(
		cam,
		"rtsp://ipeye:*****@cam.example.com:11555/live/main",
		"",
		service.RTSPPasswordMask,
	)
	want2 := "rtsp://ipeye:MainPass@cam.example.com:11555/live/main"
	if url2 != want2 {
		t.Fatalf("resolved edited URL = %q, want %q", url2, want2)
	}

	// Явно введённый новый пароль не перезаписывается сохранённым.
	url3, user3, pass3 := resolveProbeCredentials(
		cam,
		"rtsp://ipeye:NewPass@cam.example.com:11554/live/main",
		"newuser",
		"newpass",
	)
	if url3 != "rtsp://ipeye:NewPass@cam.example.com:11554/live/main" || user3 != "newuser" || pass3 != "newpass" {
		t.Fatalf("explicit new credentials were overwritten: (%q, %q, %q)", url3, user3, pass3)
	}

	// Новый пароль в поле password подставляется вместо маски ***** в URL.
	url4, _, pass4 := resolveProbeCredentials(
		cam,
		"  rtsp://ipeye:*****@cam.example.com:11554/live/main  ",
		"",
		"TypedSecret",
	)
	if url4 != "rtsp://ipeye:TypedSecret@cam.example.com:11554/live/main" || pass4 != "TypedSecret" {
		t.Fatalf("typed password did not replace mask: (%q, %q)", url4, pass4)
	}

	// Камера без Settings (как большинство камер с паролем только в RTSP URL):
	// пробелы обрезаются, пароль восстанавливается из URL и возвращается в pass.
	camNoSettings := &domain.Camera{
		MainStream: "rtsp://imp:EmbeddedPass@203.0.113.29:42554/stream=0",
		SubStream:  "rtsp://imp:EmbeddedPass@203.0.113.29:42554/stream=1",
		Settings:   nil,
	}
	url5, _, pass5 := resolveProbeCredentials(
		camNoSettings,
		"  rtsp://imp:*****@203.0.113.29:42554/stream=1 ",
		"",
		"",
	)
	if url5 != camNoSettings.SubStream || pass5 != "EmbeddedPass" {
		t.Fatalf("camera without settings failed restore: (%q, %q)", url5, pass5)
	}
}

func TestMatchCameraForMaskedProbe(t *testing.T) {
	cameras := []domain.Camera{
		{
			Name:       "NoPassword",
			MainStream: "rtsp://203.0.113.29:42554/stream=0",
		},
		{
			Name:       "Garage18-1",
			MainStream: "rtsp://imp:RealPass1@203.0.113.29:42554/stream=0",
			SubStream:  "rtsp://imp:RealPass1@203.0.113.29:42554/stream=1",
		},
		{
			Name:       "Garage47-2",
			MainStream: "rtsp://ipeye:RealPass2@cam.example.com:12554/stream=0",
		},
	}

	// Точное совпадение с замаскированным sub_stream.
	got := matchCameraForMaskedProbe(cameras, "  rtsp://imp:*****@203.0.113.29:42554/stream=1  ")
	if got == nil || got.Name != "Garage18-1" {
		t.Fatalf("exact match got %v, want Garage18-1", got)
	}

	// Совпадение по host:port при изменённом пути потока без camera_id.
	gotHost := matchCameraForMaskedProbe(cameras, "rtsp://ipeye:*****@cam.example.com:12554/live/sub")
	if gotHost == nil || gotHost.Name != "Garage47-2" {
		t.Fatalf("host:port match got %v, want Garage47-2", gotHost)
	}

	// Чужой host:port не должен сопоставляться ни с одной камерой.
	if gotNone := matchCameraForMaskedProbe(cameras, "rtsp://imp:*****@10.0.0.99:554/stream=0"); gotNone != nil {
		t.Fatalf("expected nil for unknown host:port, got %v", gotNone.Name)
	}
}
