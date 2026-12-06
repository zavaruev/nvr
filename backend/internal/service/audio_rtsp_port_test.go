package service

import "testing"

// Разговор и звук идут на RTSP-порт go2rtc из настройки, а не на зашитый 8554.
func TestAudioRTSPBaseUsesTheConfiguredPort(t *testing.T) {
	t.Setenv("GO2RTC_RTSP_BASE", "rtsp://127.0.0.1:18554")
	s := NewAudioService("http://localhost:11984", "localhost", "")
	if s.rtspBase != "localhost:18554" {
		t.Fatalf("rtspBase = %q, want localhost:18554", s.rtspBase)
	}
}

func TestAudioRTSPBaseKeepsTheHistoricalDefault(t *testing.T) {
	t.Setenv("GO2RTC_RTSP_BASE", "")
	s := NewAudioService("http://localhost:11984", "localhost", "")
	if s.rtspBase != "localhost:8554" {
		t.Fatalf("rtspBase = %q, want the old default", s.rtspBase)
	}
}
