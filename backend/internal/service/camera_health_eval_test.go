package service

import "testing"

// Load average на OpenIPC не говорит о перегрузке: вендорные потоки ядра
// висят в D-состоянии, и load1 держится около 11 даже у простаивающей
// камеры (замерено 06.12.2026: пять комнат 23-37% реальной загрузки CPU
// при load1 ~11.5). Поэтому уровень выставляется по CPU, а load1 остаётся
// только справочным числом.
func TestAHugeLoadAverageWithIdleCPUIsNotAnOverload(t *testing.T) {
	s := &CameraHealthService{}
	h := &CameraHealth{Flowing: true, Level: "ok", Load1: 11.6, CPUBusyPercent: 30}
	s.evaluate(h)
	if h.Level != "ok" {
		t.Fatalf("level = %q, want ok (issues %+v)", h.Level, h.Issues)
	}
	for _, i := range h.Issues {
		if i.Code == "overload_critical" || i.Code == "overload_high" {
			t.Fatalf("an idle camera must not be reported overloaded: %+v", h.Issues)
		}
	}
}

func TestAPeggedCPUIsCritical(t *testing.T) {
	s := &CameraHealthService{}
	h := &CameraHealth{Flowing: true, Load1: 1.0, CPUBusyPercent: 96}
	s.evaluate(h)
	if h.Level != "critical" {
		t.Fatalf("level = %q, want critical", h.Level)
	}
	found := false
	for _, i := range h.Issues {
		if i.Code == "overload_critical" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected overload_critical, got %+v", h.Issues)
	}
}

func TestAHighCPUIsAWarning(t *testing.T) {
	s := &CameraHealthService{}
	h := &CameraHealth{Flowing: true, CPUBusyPercent: 85}
	s.evaluate(h)
	if h.Level != "warning" {
		t.Fatalf("level = %q, want warning", h.Level)
	}
}

func TestNoStreamStillWinsOverCPU(t *testing.T) {
	s := &CameraHealthService{}
	h := &CameraHealth{Flowing: false, CPUBusyPercent: 10}
	s.evaluate(h)
	if h.Level != "critical" {
		t.Fatalf("level = %q, want critical for no_stream", h.Level)
	}
}

// Первый опрос ничего не знает о загрузке CPU (нужны две точки счётчика),
// и это не повод для тревоги: правило просто не применяется.
func TestUnknownCPUDoesNotRaiseOverload(t *testing.T) {
	s := &CameraHealthService{}
	h := &CameraHealth{Flowing: true, Level: "ok", Load1: 11.6, CPUBusyPercent: -1}
	s.evaluate(h)
	if h.Level != "ok" {
		t.Fatalf("level = %q, want ok when CPU is unknown", h.Level)
	}
}
