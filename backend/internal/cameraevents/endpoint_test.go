package cameraevents

import (
	"testing"

	"github.com/nvr/backend/internal/domain"
)

func TestCameraHTTPHostPort(t *testing.T) {
	tests := []struct {
		name       string
		ip         string
		customPort int
		wantURL    string
		wantDial   string
	}{
		{
			name:       "strips rtsp port and uses custom http port",
			ip:         "cam-gw.example.com:11554",
			customPort: 11080,
			wantURL:    "cam-gw.example.com:11080",
			wantDial:   "cam-gw.example.com:11080",
		},
		{
			name:       "strips rtsp port and defaults to port 80",
			ip:         "192.168.1.50:554",
			customPort: 0,
			wantURL:    "192.168.1.50",
			wantDial:   "192.168.1.50:80",
		},
		{
			name:       "plain ip with custom port",
			ip:         "192.168.1.50",
			customPort: 8081,
			wantURL:    "192.168.1.50:8081",
			wantDial:   "192.168.1.50:8081",
		},
		{
			name:       "empty ip returns empty",
			ip:         "  ",
			customPort: 8080,
			wantURL:    "",
			wantDial:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cam := domain.Camera{IP: tc.ip}
			if got := cameraHTTPHostPort(cam, tc.customPort); got != tc.wantURL {
				t.Fatalf("cameraHTTPHostPort() = %q, want %q", got, tc.wantURL)
			}
			if got := cameraHTTPDialAddr(cam, tc.customPort); got != tc.wantDial {
				t.Fatalf("cameraHTTPDialAddr() = %q, want %q", got, tc.wantDial)
			}
		})
	}
}

func TestReplaceHostWithCustomPortAndNAT(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		target string
		want   string
	}{
		{
			name:   "custom port overrides camera LAN port",
			raw:    "http://192.168.1.50:8000/onvif/events",
			target: cameraHTTPHostPort(domain.Camera{IP: "cam-gw.example.com:11554"}, 11080),
			want:   "http://cam-gw.example.com:11080/onvif/events",
		},
		{
			name:   "default port preserves camera ONVIF port while stripping LAN IP",
			raw:    "http://10.0.0.20:8000/onvif/events",
			target: cameraHTTPHostPort(domain.Camera{IP: "192.168.1.50:554"}, 0),
			want:   "http://192.168.1.50:8000/onvif/events",
		},
		{
			name:   "replaces host when neither specifies port",
			raw:    "http://10.0.0.20/onvif/device_service",
			target: cameraHTTPHostPort(domain.Camera{IP: "192.168.1.50:554"}, 0),
			want:   "http://192.168.1.50/onvif/device_service",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := replaceHost(tc.raw, tc.target); got != tc.want {
				t.Fatalf("replaceHost(%q, %q) = %q, want %q", tc.raw, tc.target, got, tc.want)
			}
		})
	}
}
