package service

import "testing"

// Внутренний источник внешнего алиаса должен указывать на ТОТ RTSP-порт
// go2rtc, который реально слушает. Раньше здесь был зашит 8554, а стенд
// слушает 18554 (GO2RTC_RTSP_BASE): алиас вёл в мёртвый порт, и телефон
// получал DESCRIBE 404 на каждой камере.
func TestRTSPBaseFollowsTheConfiguredGo2rtcPort(t *testing.T) {
	t.Setenv("GO2RTC_RTSP_BASE", "rtsp://127.0.0.1:18554/")
	s := NewExternalRTSPService("http://localhost:11984")
	if got := s.rtspBase(); got != "rtsp://127.0.0.1:18554" {
		t.Fatalf("rtspBase = %q, want rtsp://127.0.0.1:18554", got)
	}
}

func TestRTSPBaseKeepsTheHistoricalDefault(t *testing.T) {
	t.Setenv("GO2RTC_RTSP_BASE", "")
	s := NewExternalRTSPService("http://localhost:11984")
	if got := s.rtspBase(); got != "rtsp://127.0.0.1:8554" {
		t.Fatalf("rtspBase = %q, want the old default", got)
	}
}
